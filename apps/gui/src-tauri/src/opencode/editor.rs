use super::document::{self, FieldChange, Format};
use super::undo::{self, DirectoryIdentity, JournalState, UndoField, UndoRecord};
use super::{
    config_format, generation, json_name, open_at, publish, read_file, reject_acl, verify_backup,
    Directory, Plans, Stamp, Target, Version, ROUTER_PROVIDER, ROUTER_PROVIDERS,
};
use crate::error::Code;
use crate::services;
use crate::settings::{Settings, SettingsStore};
use crate::{core::CoreManager, paths::CorePaths};
use serde::{Deserialize, Serialize};
use serde_json::{json, Map, Value};
use std::{
    collections::{BTreeMap, BTreeSet},
    io::Write,
    os::fd::AsRawFd,
    os::unix::fs::{MetadataExt, PermissionsExt},
    path::{Path, PathBuf},
    sync::Arc,
    time::{SystemTime, UNIX_EPOCH},
};
use tauri::Manager;

const MAX_EDITS: usize = 256;
const MAX_FIELDS: usize = 2048;
const MAX_CHANGES: usize = 1024;
// OpenCode and the control API both treat numeric limits as JavaScript safe
// integers. A larger value cannot be compared or written faithfully.
const MAX_SAFE_LIMIT: u64 = 9_007_199_254_740_991;
const NEW_FILE: &[u8] = b"{\n  \"$schema\": \"https://opencode.ai/config.json\"\n}\n";
pub(super) const SCHEMA_URL: &str = "https://opencode.ai/config.json";
const PACKAGE: &str = "@opencode/ai/providers/openai-compatible/responses";
const CHAT_PACKAGE: &str = "@opencode/ai/providers/openai-compatible";
const V1_PACKAGE: &str = "@ai-sdk/openai-compatible";
fn recognized_package(name: &str) -> bool {
    name == PACKAGE || name == CHAT_PACKAGE
}

#[derive(Clone, Debug, PartialEq, Eq, Serialize)]
#[serde(tag = "kind", rename_all = "snake_case")]
pub enum ModelField {
    Root,
    SmallModel,
    Agent { agent_id: String },
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct ModelFieldWire {
    kind: String,
    agent_id: Option<String>,
}

impl<'de> Deserialize<'de> for ModelField {
    fn deserialize<D: serde::Deserializer<'de>>(deserializer: D) -> Result<Self, D::Error> {
        let wire = ModelFieldWire::deserialize(deserializer)?;
        match (wire.kind.as_str(), wire.agent_id) {
            ("root", None) => Ok(Self::Root),
            ("small_model", None) => Ok(Self::SmallModel),
            ("agent", Some(agent_id)) if safe_agent_id(&agent_id) => Ok(Self::Agent { agent_id }),
            _ => Err(serde::de::Error::custom("invalid model field")),
        }
    }
}

#[derive(Clone, Debug, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct ModelEdit {
    field: ModelField,
    value: Option<String>,
}

#[derive(Clone, Debug, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct AutoEdit {
    field: ModelField,
    router: String,
    fallback: String,
}

// Per-route OpenCode v2 wire protocol. Only the two runtimes this gateway can
// serve are selectable: the Messages package always sends an anthropic-beta
// header that Core rejects, and Gemini remains unverified, so both stay out.
#[derive(Clone, Copy, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum RouteProtocol {
    Chat,
    Responses,
}

impl RouteProtocol {
    fn package(self) -> &'static str {
        match self {
            Self::Chat => CHAT_PACKAGE,
            Self::Responses => PACKAGE,
        }
    }

    fn from_package(package: &str) -> Option<Self> {
        match package {
            CHAT_PACKAGE => Some(Self::Chat),
            PACKAGE => Some(Self::Responses),
            _ => None,
        }
    }
}

#[derive(Clone, Debug, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct RouteProtocolEdit {
    route: String,
    protocol: RouteProtocol,
}

#[derive(Clone, Debug, Serialize)]
#[serde(tag = "kind", rename_all = "snake_case")]
pub enum EditIntent {
    Edit {
        edits: Vec<ModelEdit>,
        sync_router: bool,
        /// Automatic bindings confirmed by this same preview. A no-op binding
        /// may be approved without changing the file; it never writes a second
        /// model field.
        auto: Vec<AutoEdit>,
        /// Per-route OpenCode v2 package overrides. The route must already be
        /// declared in the canonical provider; agent references are untouched.
        protocols: Vec<RouteProtocolEdit>,
    },
    Undo {
        undo_id: String,
    },
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct EditIntentWire {
    kind: String,
    edits: Option<Vec<ModelEdit>>,
    sync_router: Option<bool>,
    auto: Option<Vec<AutoEdit>>,
    protocols: Option<Vec<RouteProtocolEdit>>,
    undo_id: Option<String>,
}

impl<'de> Deserialize<'de> for EditIntent {
    fn deserialize<D: serde::Deserializer<'de>>(deserializer: D) -> Result<Self, D::Error> {
        let wire = EditIntentWire::deserialize(deserializer)?;
        match (
            wire.kind.as_str(),
            wire.edits,
            wire.sync_router,
            wire.auto,
            wire.protocols,
            wire.undo_id,
        ) {
            ("edit", Some(edits), Some(sync_router), auto, protocols, None) => Ok(Self::Edit {
                edits,
                sync_router,
                auto: auto.unwrap_or_default(),
                protocols: protocols.unwrap_or_default(),
            }),
            ("undo", None, None, None, None, Some(undo_id)) => Ok(Self::Undo { undo_id }),
            _ => Err(serde::de::Error::custom("invalid edit intent")),
        }
    }
}

#[derive(Clone, Debug, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct ConfigPreviewRequest {
    generation: String,
    baseline_id: String,
    draft_revision: String,
    intent: EditIntent,
}

#[derive(Clone, Debug, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct ConfigWriteRequest {
    generation: String,
    plan_id: String,
}

#[derive(Clone, Debug, Serialize)]
pub struct ModelProjection {
    field: ModelField,
    value: Option<String>,
    editable: bool,
    inherited: bool,
    scope: Option<AgentScope>,
    input_limit: Option<u64>,
    reason: Option<String>,
}

// Effective v2 package for one declared canonical route: the model package
// when present, otherwise the provider-level package. None means neither is a
// recognized Chat/Responses runtime, so the editor must not guess one.
#[derive(Clone, Debug, Serialize)]
pub struct RouteProtocolProjection {
    route: String,
    protocol: Option<RouteProtocol>,
}
#[derive(Clone, Copy, Debug, PartialEq, Eq, Serialize)]
#[serde(rename_all = "snake_case")]
pub enum AgentScope {
    Primary,
    Subagent,
    All,
}

#[derive(Clone, Debug, Serialize)]
pub struct ConfigProjection {
    target: Target,
    baseline_id: String,
    exists: bool,
    fields: Vec<ModelProjection>,
    opencode_models: Vec<String>,
    router_models: Vec<String>,
    router_declared: Vec<String>,
    router_disabled: Vec<String>,
    route_protocols: Vec<RouteProtocolProjection>,
    router_ready: bool,
    warnings: Vec<String>,
    undo_id: Option<String>,
}

#[derive(Clone, Debug, Serialize)]
pub struct ConfigPreview {
    target: Target,
    baseline_id: String,
    draft_revision: String,
    plan_id: String,
    lines: Vec<String>,
    warnings: Vec<String>,
}

#[derive(Clone, Copy, Debug, Serialize)]
#[serde(rename_all = "snake_case")]
pub enum WriteStatus {
    Saved,
}

#[derive(Clone, Debug, Serialize)]
pub struct ConfigWriteResult {
    projection: ConfigProjection,
    status: WriteStatus,
}

#[derive(Clone, Debug)]
pub(super) struct Baseline {
    id: String,
    target: Target,
    raw: Option<Vec<u8>>,
    stamp: Option<Stamp>,
    directory: DirectoryIdentity,
    missing_parent: bool,
    format: Format,
    value: Value,
    settings: Settings,
    legacy_token: Option<String>,
    core_routes: Option<BTreeSet<String>>,
}

#[derive(Clone, Debug)]
struct RouteBinding {
    paths: CorePaths,
    settings: Settings,
    generation: Value,
    provider: Value,
    routes: BTreeSet<String>,
}

#[derive(Clone, Debug)]
struct PlanCheck {
    version: Version,
    ownership: EntryOwnership,
    sync_router: bool,
    // Router provider ids whose enabled/disabled policy this plan depended on.
    router_ids: Vec<&'static str>,
}

// A file that already uses only the V1 provider/agent maps keeps that shape
// when a Router entry has to be created. Mixed or V2 files use the native V2
// shape. A brand-new empty file keeps the editor's V2 default.
fn file_version(value: &Value) -> Version {
    if value.get("providers").is_some() || value.get("agents").is_some() {
        Version::V2
    } else if value.get("provider").is_some() || value.get("agent").is_some() {
        Version::V1
    } else {
        Version::V2
    }
}

#[derive(Clone, Debug)]
struct Plan {
    id: String,
    baseline_id: String,
    target: Target,
    directory: DirectoryIdentity,
    missing_parent: bool,
    original: Option<Vec<u8>>,
    original_stamp: Option<Stamp>,
    next: Vec<u8>,
    fields: Vec<UndoField>,
    auto: Vec<AutoBinding>,
    owned_plugin: Option<undo::OwnedPluginChange>,
    settings: Settings,
    route: Option<RouteBinding>,
    check: Option<PlanCheck>,
    sibling: Option<SiblingGuard>,
}

// The approved automatic binding for one Agent. The file value is already the
// Router reference; this only makes the fallback authoritative in GUI settings.
#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub(super) struct AutoBinding {
    pub(super) agent_id: String,
    pub(super) before: Option<String>,
    pub(super) router: String,
    pub(super) fallback: String,
}

#[derive(Default)]
pub(super) struct State {
    serial: u64,
    baseline: Option<Baseline>,
    plan: Option<Plan>,
}

impl State {
    pub(super) fn invalidate(&mut self) {
        self.baseline = None;
        self.plan = None;
    }
    fn next_id(&mut self) -> Result<String, Code> {
        if self.serial == 0 {
            self.serial = 1;
        }
        let id = self.serial;
        self.serial = self.serial.checked_add(1).ok_or(Code::Io)?;
        Ok(id.to_string())
    }
}

#[derive(Clone, Debug)]
struct Current {
    raw: Option<Vec<u8>>,
    stamp: Option<Stamp>,
    directory: DirectoryIdentity,
    missing_parent: bool,
}

fn directory_identity(directory: &Directory) -> Result<DirectoryIdentity, Code> {
    let metadata = directory
        .file
        .metadata()
        .map_err(|_| Code::ConfigUnreadable)?;
    if !metadata.is_dir() || metadata.uid() != unsafe { libc::getuid() } {
        return Err(Code::ConfigUnreadable);
    }
    Ok(DirectoryIdentity {
        dev: metadata.dev(),
        ino: metadata.ino(),
    })
}

fn checked_read(directory: &Directory, name: &str) -> Result<Option<(Vec<u8>, Stamp)>, Code> {
    let file = match open_at(&directory.file, name.as_ref(), libc::O_RDONLY, 0) {
        Ok(file) => file,
        Err(error) if error.kind() == std::io::ErrorKind::NotFound => return Ok(None),
        Err(_) => return Err(Code::ConfigUnreadable),
    };
    let metadata = file.metadata().map_err(|_| Code::ConfigUnreadable)?;
    if !metadata.is_file() || metadata.uid() != unsafe { libc::getuid() } {
        return Err(Code::ConfigUnreadable);
    }
    reject_acl(&file)?;
    read_file(file)
}

fn read_target(path: &Path) -> Result<Current, Code> {
    let directory = Directory::open(path.parent().ok_or(Code::ConfigInvalid)?)?;
    directory.validate()?;
    reject_acl(&directory.file)?;
    let identity = directory_identity(&directory)?;
    let name = json_name(path)?;
    let missing_parent = !directory.missing.is_empty();
    let old = if missing_parent {
        None
    } else {
        checked_read(&directory, name)?
    };
    Ok(Current {
        raw: old.as_ref().map(|(raw, _)| raw.clone()),
        stamp: old.map(|(_, stamp)| stamp),
        directory: identity,
        missing_parent,
    })
}

#[cfg(test)]
fn read_baseline(store: &SettingsStore, target: Target, id: String) -> Result<Baseline, Code> {
    let current = read_target(&target.path)?;
    baseline_from_current(store, target, id, current)
}

fn read_selected_baseline(
    store: &SettingsStore,
    plans: &mut super::PlanState,
    target: Target,
    id: String,
) -> Result<Baseline, Code> {
    let current = read_target(&target.path)?;
    plans.observe_selected_file(current.raw.is_some())?;
    baseline_from_current(store, target, id, current)
}

fn baseline_from_current(
    store: &SettingsStore,
    target: Target,
    id: String,
    current: Current,
) -> Result<Baseline, Code> {
    if current.missing_parent && !target.is_default {
        return Err(Code::OpencodeUnsupported);
    }
    let format = config_format(&target.path)?;
    let value = match &current.raw {
        Some(raw) => document::parse(raw, format)?.value,
        None => json!({}),
    };
    let settings = store.get()?;
    Ok(Baseline {
        id,
        target,
        raw: current.raw,
        stamp: current.stamp,
        directory: current.directory,
        missing_parent: current.missing_parent,
        format,
        value,
        settings,
        legacy_token: super::legacy_default_token(store),
        core_routes: None,
    })
}

fn same_current(baseline: &Baseline, current: &Current) -> bool {
    baseline.raw == current.raw
        && baseline.stamp == current.stamp
        && baseline.directory == current.directory
        && baseline.missing_parent == current.missing_parent
}

pub(super) fn safe_token(value: &str, max: usize) -> bool {
    !value.is_empty()
        && value.len() <= max
        && value.bytes().all(|byte| {
            byte.is_ascii_alphanumeric() || matches!(byte, b'.' | b'_' | b'-' | b':' | b'@' | b'+')
        })
}

pub(super) fn safe_model_component(value: &str) -> bool {
    !value.is_empty()
        && value.len() <= 256
        && value.bytes().all(|byte| {
            byte.is_ascii_alphanumeric()
                || matches!(byte, b'.' | b'_' | b'-' | b':' | b'@' | b'+' | b'/')
        })
}

// Agent IDs are JSON object keys. Nested file-based agents use slash-separated
// segments (`team/reviewer`), so each segment keeps the existing safe slug
// shape while the total stays bounded.
fn safe_agent_id(value: &str) -> bool {
    (1..=256).contains(&value.len()) && value.split('/').all(crate::control::slug)
}

fn safe_provider_id(value: &str) -> bool {
    !value.is_empty()
        && value.len() <= 256
        && value.bytes().all(|byte| {
            byte.is_ascii_alphanumeric() || matches!(byte, b'.' | b'_' | b'-' | b':' | b'@' | b'+')
        })
}

fn safe_model_ref(value: &str) -> bool {
    let Some((provider, rest)) = value.split_once('/') else {
        return false;
    };
    if !safe_provider_id(provider) {
        return false;
    }
    let (model, variant) = match rest.rsplit_once('#') {
        Some((model, variant)) => (model, Some(variant)),
        None => (rest, None),
    };
    safe_model_component(model)
        && variant.is_none_or(|variant| safe_token(variant, 64))
        && provider.len() + 1 + rest.len() <= 512
}

fn model_ref_parts(value: &str) -> Option<(&str, &str, Option<&str>)> {
    let (provider, rest) = value.split_once('/')?;
    let (model, variant) = match rest.rsplit_once('#') {
        Some((model, variant)) => (model, Some(variant)),
        None => (rest, None),
    };
    Some((provider, model, variant))
}

fn parse_model(value: Option<&Value>) -> (Option<String>, bool, Option<&'static str>) {
    match value {
        None => (None, true, None),
        Some(Value::String(value)) if safe_model_ref(value) => (Some(value.clone()), true, None),
        Some(Value::String(_)) => (None, false, Some("不支持的模型引用")),
        Some(Value::Object(map)) => {
            let allowed =
                map.len() == 2 && map.contains_key("providerID") && map.contains_key("model")
                    || map.len() == 3
                        && map.contains_key("providerID")
                        && map.contains_key("model")
                        && map.contains_key("variant");
            let provider = map.get("providerID").and_then(Value::as_str);
            let model = map.get("model").and_then(Value::as_str);
            let variant = map.get("variant").and_then(Value::as_str);
            if !allowed
                || provider.is_none_or(|provider| !safe_provider_id(provider))
                || model.is_none_or(|model| !safe_model_component(model))
                || (map.contains_key("variant") && variant.is_none())
                || variant.is_some_and(|variant| !safe_token(variant, 64))
            {
                return (None, false, Some("不支持的模型对象"));
            }
            let reference = format!(
                "{}/{}{}",
                provider.unwrap_or_default(),
                model.unwrap_or_default(),
                variant.map_or_else(String::new, |variant| format!("#{variant}"))
            );
            if safe_model_ref(&reference) {
                (Some(reference), true, None)
            } else {
                (None, false, Some("不支持的模型对象"))
            }
        }
        Some(_) => (None, false, Some("不支持的模型值")),
    }
}

fn marker_count(headers: &Map<String, Value>) -> Vec<String> {
    headers
        .keys()
        .filter(|key| key.eq_ignore_ascii_case("X-ModelRouter-Client"))
        .cloned()
        .collect()
}

// OpenCode v2 reads native entries from `providers` and keeps the older
// `provider` map for v1 entries. A native entry for the same id shadows the v1
// entry within one file, so the projection must resolve each id once, with its
// real shape, instead of merging the two maps by bare model id.
pub(super) fn router_entry<'a>(
    value: &'a Value,
    id: &str,
) -> Option<(&'a Map<String, Value>, Version)> {
    if let Some(entry) = value
        .get("providers")
        .and_then(Value::as_object)
        .and_then(|providers| providers.get(id))
    {
        return entry.as_object().map(|entry| (entry, Version::V2));
    }
    value
        .get("provider")
        .and_then(Value::as_object)
        .and_then(|providers| providers.get(id))
        .and_then(Value::as_object)
        .map(|entry| (entry, Version::V1))
}

fn router_entry_path(id: &str, version: Version) -> Vec<String> {
    vec![version.providers().into(), id.into()]
}

fn router_shape_for(value: &Value, id: &str) -> bool {
    let Some((local, version)) = router_entry(value, id) else {
        return false;
    };
    let (package_key, options_key) = match version {
        Version::V1 => ("npm", "options"),
        Version::V2 => ("package", "settings"),
    };
    let Some(options) = local.get(options_key).and_then(Value::as_object) else {
        return false;
    };
    let Some(models) = local.get("models").and_then(Value::as_object) else {
        return false;
    };
    let headers = match version {
        Version::V1 => options.get("headers"),
        Version::V2 => local.get("headers"),
    };
    if local
        .get(package_key)
        .is_some_and(|value| !value.is_string())
        || options
            .get("baseURL")
            .is_some_and(|value| !value.is_string())
        || options
            .get("apiKey")
            .is_some_and(|value| !value.is_string())
        || headers.is_some_and(|value| !value.is_object())
        || models.values().any(|value| !value.is_object())
        || models.keys().any(|route| !crate::control::slug(route))
        || models
            .values()
            .filter_map(|model| model.get("variants"))
            .any(|variants| !valid_variants(variants, version))
    {
        return false;
    }
    if let Some(headers) = headers.and_then(Value::as_object) {
        if marker_count(headers).len() > 1 {
            return false;
        }
    }
    true
}

fn valid_variants(value: &Value, version: Version) -> bool {
    if let Some(variants) = value.as_object() {
        return variants
            .iter()
            .all(|(name, definition)| safe_token(name, 64) && definition.is_object());
    }
    let mut seen = BTreeSet::new();
    version == Version::V2
        && value.as_array().is_some_and(|variants| {
            variants.iter().all(|variant| {
                let Some(id) = variant.get("id").and_then(Value::as_str) else {
                    return false;
                };
                safe_token(id, 64)
                    && seen.insert(id)
                    && variant.as_object().is_some_and(|fields| {
                        fields.iter().all(|(key, value)| match key.as_str() {
                            "id" => true,
                            "settings" | "body" => value.is_object(),
                            "headers" => value
                                .as_object()
                                .is_some_and(|headers| headers.values().all(Value::is_string)),
                            _ => false,
                        })
                    })
            })
        })
}

fn named_variant<'a>(variants: &'a Value, id: &str) -> Option<&'a Value> {
    if let Some(entries) = variants.as_array() {
        entries
            .iter()
            .find(|entry| entry["id"].as_str() == Some(id))
    } else {
        variants.get(id).filter(|definition| {
            definition.is_object() && definition["disabled"].as_bool() != Some(true)
        })
    }
}

// `disabled_providers` and a non-empty `enabled_providers` are routing policy.
// `None` means the policy cannot be read confidently, so it must not authorize
// a write or a selection. The policy is evaluated per actual provider ID: the
// pre-rename `model-router` and `local-router` are not aliases of `sluice` for
// filtering even though all three route to the same gateway.
pub(super) fn router_policy_for(value: &Value, id: &str) -> Option<bool> {
    if let Some(disabled) = value.get("disabled_providers") {
        let disabled = disabled.as_array()?;
        if disabled
            .iter()
            .any(|entry| entry.as_str().is_none_or(|entry| !safe_token(entry, 256)))
        {
            return None;
        }
        if disabled.iter().any(|entry| entry.as_str() == Some(id)) {
            return Some(false);
        }
    }
    if let Some(enabled) = value.get("enabled_providers") {
        let enabled = enabled.as_array()?;
        if enabled
            .iter()
            .any(|entry| entry.as_str().is_none_or(|entry| !safe_token(entry, 256)))
        {
            return None;
        }
        if !enabled.iter().any(|entry| entry.as_str() == Some(id)) {
            return Some(false);
        }
    }
    Some(true)
}
fn router_enabled(value: &Value, id: &str) -> bool {
    router_policy_for(value, id) == Some(true)
}
fn check_router_policy(value: &Value, id: &str) -> Result<(), Code> {
    if router_policy_for(value, id) == Some(true) {
        Ok(())
    } else {
        Err(Code::OpencodeConflict)
    }
}
// The selectable declaration set is qualified by its real provider entry. A
// bare model id from either map must never be presented as a new item.
fn provider_model<'a>(
    value: &'a Value,
    provider: &str,
    model: &str,
) -> Option<(&'a Map<String, Value>, Version)> {
    let (entry, version) = router_entry(value, provider)?;
    entry
        .get("models")
        .and_then(Value::as_object)
        .and_then(|models| models.get(model))
        .and_then(Value::as_object)
        .map(|model| (model, version))
}

fn declared_variants(value: &Value, provider: &str, route: &str) -> Vec<String> {
    let Some((model, version)) = provider_model(value, provider, route) else {
        return Vec::new();
    };
    let Some(variants) = model.get("variants") else {
        return Vec::new();
    };
    if !valid_variants(variants, version) {
        return Vec::new();
    }
    let mut names: Vec<String> = if let Some(variants) = variants.as_array() {
        variants
            .iter()
            .filter_map(|variant| variant.get("id").and_then(Value::as_str))
            .map(str::to_owned)
            .collect()
    } else {
        variants
            .as_object()
            .map(|variants| {
                variants
                    .iter()
                    .filter(|(_, definition)| {
                        definition.is_object() && definition["disabled"].as_bool() != Some(true)
                    })
                    .map(|(name, _)| name.clone())
                    .collect()
            })
            .unwrap_or_default()
    };
    names.sort();
    names.dedup();
    names
}

fn model_input_limit(value: &Value, reference: &str) -> Option<u64> {
    let (provider, route, _) = model_ref_parts(reference)?;
    let (model, _) = provider_model(value, provider, route)?;
    limit_input(model)
}

fn limit_input(model: &Map<String, Value>) -> Option<u64> {
    let limit = model.get("limit").and_then(Value::as_object)?;
    ["input", "context"].into_iter().find_map(|key| {
        limit
            .get(key)
            .and_then(Value::as_u64)
            .filter(|value| (1..=MAX_SAFE_LIMIT).contains(value))
    })
}

fn binding_input_limit(binding: &RouteBinding, reference: &str) -> Option<u64> {
    let (_, route, _) = model_ref_parts(reference)?;
    binding
        .provider
        .get("models")
        .and_then(Value::as_object)
        .and_then(|models| models.get(route))
        .and_then(Value::as_object)
        .and_then(limit_input)
}

fn agent_source<'a>(value: &'a Value, id: &str) -> Option<(&'a Value, &'static str)> {
    if let Some(agent) = value
        .get("agents")
        .and_then(Value::as_object)
        .and_then(|agents| agents.get(id))
    {
        return Some((agent, "agents"));
    }
    value
        .get("agent")
        .and_then(Value::as_object)
        .and_then(|agents| agents.get(id))
        .map(|agent| (agent, "agent"))
}

fn agent_scope(agent: &Map<String, Value>) -> Option<AgentScope> {
    match agent.get("mode").and_then(Value::as_str) {
        Some("subagent") => Some(AgentScope::Subagent),
        Some("all") => Some(AgentScope::All),
        Some("primary") => Some(AgentScope::Primary),
        Some(_) => None,
        None => Some(AgentScope::Primary),
    }
}

fn legacy_agent_model(
    agent: &Map<String, Value>,
    source: &str,
) -> (Option<String>, bool, Option<&'static str>) {
    let (value, editable, reason) = parse_model(agent.get("model"));
    let Some(value) = value else {
        return (value, editable, reason);
    };
    if source != "agent" || value.contains('#') {
        return (Some(value), editable, reason);
    }
    let Some(variant) = agent.get("variant") else {
        return (Some(value), editable, reason);
    };
    let Some(variant) = variant.as_str().filter(|variant| safe_token(variant, 64)) else {
        return (None, false, Some("不支持的 variant"));
    };
    (Some(format!("{value}#{variant}")), editable, reason)
}

fn opencode_declarations(value: &Value) -> Vec<String> {
    let mut providers: BTreeMap<String, &Map<String, Value>> = BTreeMap::new();
    for key in ["provider", "providers"] {
        let Some(entries) = value.get(key).and_then(Value::as_object) else {
            continue;
        };
        for (id, entry) in entries {
            if !safe_provider_id(id) || ROUTER_PROVIDERS.contains(&id.as_str()) {
                continue;
            }
            let Some(entry) = entry.as_object() else {
                continue;
            };
            providers.insert(id.clone(), entry);
        }
    }
    let mut refs = BTreeSet::new();
    for (provider, entry) in providers {
        let Some(models) = entry.get("models").and_then(Value::as_object) else {
            continue;
        };
        for (route, model) in models {
            if !safe_model_component(route)
                || !model.is_object()
                || model.get("disabled").and_then(Value::as_bool) == Some(true)
            {
                continue;
            }
            refs.insert(format!("{provider}/{route}"));
            for variant in declared_variants(value, &provider, route) {
                refs.insert(format!("{provider}/{route}#{variant}"));
            }
        }
    }
    refs.into_iter().take(MAX_FIELDS).collect()
}

fn declared_router_refs(value: &Value) -> BTreeSet<String> {
    let mut refs = BTreeSet::new();
    for id in ROUTER_PROVIDERS {
        let Some((entry, _)) = router_entry(value, id) else {
            continue;
        };
        let Some(models) = entry.get("models").and_then(Value::as_object) else {
            continue;
        };
        for route in models.keys().filter(|route| crate::control::slug(route)) {
            refs.insert(format!("{id}/{route}"));
            for variant in declared_variants(value, id, route) {
                refs.insert(format!("{id}/{route}#{variant}"));
            }
        }
    }
    refs
}

#[derive(Clone, Copy, Debug)]
pub(super) struct RouterRef<'a> {
    pub(super) provider: &'a str,
    pub(super) route: &'a str,
    pub(super) variant: Option<&'a str>,
}

fn is_legacy_router(provider: &str) -> bool {
    ROUTER_PROVIDERS
        .iter()
        .any(|id| *id != ROUTER_PROVIDER && *id == provider)
}

pub(super) fn parse_router_ref(value: &str) -> Option<RouterRef<'_>> {
    let (provider, rest) = value.split_once('/')?;
    if !ROUTER_PROVIDERS.contains(&provider) {
        return None;
    }
    let (route, variant) = match rest.rsplit_once('#') {
        Some((route, variant)) => (route, Some(variant)),
        None => (rest, None),
    };
    if !safe_model_component(route) || variant.is_some_and(|variant| !safe_token(variant, 64)) {
        return None;
    }
    Some(RouterRef {
        provider,
        route,
        variant,
    })
}

// Narrow boundary helpers for the automatic-binding module. They keep the same
// reference and identifier grammar as the editor instead of re-implementing it.
pub(super) fn quota_valid_agent_id(value: &str) -> bool {
    safe_agent_id(value)
}

pub(super) fn quota_valid_model_ref_for_provider(value: &str) -> bool {
    safe_provider_id(value)
}

pub(super) fn quota_valid_model_component(value: &str) -> bool {
    safe_model_component(value)
}

pub(super) fn quota_is_router_ref(value: &str) -> bool {
    parse_router_ref(value).is_some_and(|reference| ROUTER_PROVIDERS.contains(&reference.provider))
}

pub(super) fn quota_is_opencode_ref(value: &str) -> bool {
    safe_model_ref(value) && parse_router_ref(value).is_none()
}

pub(super) fn quota_route_id(value: &str) -> Option<String> {
    let reference = parse_router_ref(value)?;
    ROUTER_PROVIDERS
        .contains(&reference.provider)
        .then(|| reference.route.to_owned())
}

// A router reference is valid only when the same provider entry declares the
// model, and the variant is a real definition in that entry.
pub(super) fn router_ref_declared(value: &Value, reference: &RouterRef<'_>) -> bool {
    let Some((entry, version)) = router_entry(value, reference.provider) else {
        return false;
    };
    let Some(model) = entry
        .get("models")
        .and_then(Value::as_object)
        .and_then(|models| models.get(reference.route))
        .and_then(Value::as_object)
    else {
        return false;
    };
    match reference.variant {
        None => true,
        Some(variant) => model
            .get("variants")
            .filter(|variants| valid_variants(variants, version))
            .and_then(|variants| named_variant(variants, variant))
            .is_some(),
    }
}

// Ownership needs a durable, file-bound write history from this software.
// Even an empty object can shadow declarations and cannot be adopted.
#[derive(Clone, Copy, Debug, PartialEq, Eq, Default)]
pub(super) enum EntryOwnership {
    #[default]
    Absent,
    Proven,
}

pub(super) fn new_entry_ownership(
    store: &SettingsStore,
    target: &Path,
    directory: &DirectoryIdentity,
    value: &Value,
    version: Version,
) -> Result<EntryOwnership, Code> {
    let Some(entry) = value
        .get(version.providers())
        .and_then(Value::as_object)
        .and_then(|providers| providers.get(ROUTER_PROVIDER))
        .and_then(Value::as_object)
    else {
        return Ok(EntryOwnership::Absent);
    };
    if entry.is_empty() {
        return Ok(EntryOwnership::Absent);
    }
    let path = router_entry_path(ROUTER_PROVIDER, version);
    let path: Vec<_> = path.iter().map(String::as_str).collect();
    if undo::wrote_entry(store, target, directory, &path, value)? {
        Ok(EntryOwnership::Proven)
    } else {
        Ok(EntryOwnership::Absent)
    }
}

pub(super) fn entry_ownership(
    store: &SettingsStore,
    baseline: &Baseline,
    version: Version,
) -> Result<EntryOwnership, Code> {
    new_entry_ownership(
        store,
        &baseline.target.path,
        &baseline.directory,
        &baseline.value,
        version,
    )
}

fn edit_provider_version(value: &Value, sync_router: bool) -> Version {
    if sync_router {
        Version::V2
    } else {
        router_entry(value, ROUTER_PROVIDER)
            .map_or_else(|| file_version(value), |(_, version)| version)
    }
}

// OpenCode layers the default global `opencode.jsonc` over `opencode.json`.
// This editor writes one selected file, so a sibling that declares a router
// entry, disables the new id, or cannot be read makes a single-file write
// unsafe. The guard records the sibling bytes so commit can also refuse a file
// that appeared or changed after preview.
#[derive(Clone, Debug)]
pub(super) struct SiblingGuard {
    path: PathBuf,
    directory: DirectoryIdentity,
    missing_parent: bool,
    snapshot: Option<(Vec<u8>, Stamp)>,
}

fn sibling_path(target: &Target) -> Option<PathBuf> {
    if !target.is_default {
        return None;
    }
    target
        .path
        .parent()
        .map(|parent| parent.join("opencode.jsonc"))
}

fn sibling_value(current: &Current) -> Result<Value, Code> {
    match &current.raw {
        Some(raw) => document::parse(raw, Format::Jsonc)
            .map(|parsed| parsed.value)
            .map_err(|_| Code::OpencodeConflict),
        None => Ok(json!({})),
    }
}

fn check_sibling_config(value: &Value) -> Result<(), Code> {
    value.as_object().ok_or(Code::OpencodeConflict)?;
    // The provider flow always writes the canonical entry; a sibling policy
    // that disables that actual id is unsafe.
    check_router_policy(value, ROUTER_PROVIDER)?;
    for key in ["provider", "providers"] {
        let Some(providers) = value.get(key) else {
            continue;
        };
        let providers = providers.as_object().ok_or(Code::OpencodeConflict)?;
        if ROUTER_PROVIDERS
            .iter()
            .any(|id| providers.contains_key(*id))
        {
            return Err(Code::OpencodeConflict);
        }
    }
    let router_ref = |model: &Value| {
        model.as_str().and_then(parse_router_ref).is_some()
            || model["providerID"]
                .as_str()
                .is_some_and(|provider| ROUTER_PROVIDERS.contains(&provider))
    };
    if ["model", "small_model"]
        .iter()
        .any(|key| value.get(*key).is_some_and(router_ref))
        || ["agent", "agents"].iter().any(|key| {
            value[*key].as_object().is_some_and(|agents| {
                agents
                    .values()
                    .any(|agent| agent.get("model").is_some_and(router_ref))
            })
        })
    {
        return Err(Code::OpencodeConflict);
    }
    Ok(())
}

pub(super) fn sibling_guard(target: &Target) -> Result<Option<SiblingGuard>, Code> {
    sibling_guard_with(target, check_sibling_config)
}

fn sibling_guard_with(
    target: &Target,
    check: impl FnOnce(&Value) -> Result<(), Code>,
) -> Result<Option<SiblingGuard>, Code> {
    let Some(path) = sibling_path(target) else {
        return Ok(None);
    };
    let current = read_target(&path)?;
    let value = sibling_value(&current)?;
    check(&value)?;
    let snapshot = match (current.raw, current.stamp) {
        (Some(raw), Some(stamp)) => Some((raw, stamp)),
        (None, None) => None,
        _ => return Err(Code::OpencodeConflict),
    };
    Ok(Some(SiblingGuard {
        path,
        directory: current.directory,
        missing_parent: current.missing_parent,
        snapshot,
    }))
}

pub(super) fn verify_sibling_guard(path: &Path, guard: &SiblingGuard) -> Result<(), Code> {
    let expected = path
        .parent()
        .map(|parent| parent.join("opencode.jsonc"))
        .ok_or(Code::ConfigInvalid)?;
    if guard.path != expected {
        return Err(Code::OpencodeConflict);
    }
    let current = read_target(&guard.path)?;
    let unchanged = current.directory == guard.directory
        && current.missing_parent == guard.missing_parent
        && current.raw.as_deref() == guard.snapshot.as_ref().map(|(raw, _)| raw.as_slice())
        && current.stamp.as_ref() == guard.snapshot.as_ref().map(|(_, stamp)| stamp);
    // The plan was checked against these exact bytes when previewed.
    unchanged.then_some(()).ok_or(Code::OpencodeConflict)
}

fn check_edit_sibling(
    value: &Value,
    changes: &[UndoField],
    ids: &BTreeSet<&str>,
) -> Result<(), Code> {
    let root = value.as_object().ok_or(Code::OpencodeConflict)?;
    for id in ids {
        check_router_policy(value, id)?;
        for key in ["provider", "providers"] {
            if let Some(providers) = root.get(key) {
                if providers
                    .as_object()
                    .ok_or(Code::OpencodeConflict)?
                    .contains_key(*id)
                {
                    return Err(Code::OpencodeConflict);
                }
            }
        }
    }
    for change in changes {
        match change.path.as_slice() {
            [key] if matches!(key.as_str(), "model" | "small_model") => {
                if root.contains_key(key) {
                    return Err(Code::OpencodeConflict);
                }
            }
            [map, id, leaf] if matches!(map.as_str(), "agent" | "agents") => {
                for key in ["agent", "agents"] {
                    let Some(agents) = root.get(key) else {
                        continue;
                    };
                    let agents = agents.as_object().ok_or(Code::OpencodeConflict)?;
                    if let Some(agent) = agents.get(id) {
                        let agent = agent.as_object().ok_or(Code::OpencodeConflict)?;
                        if agent.contains_key("model") || agent.contains_key(leaf) {
                            return Err(Code::OpencodeConflict);
                        }
                    }
                }
            }
            _ => {}
        }
    }
    Ok(())
}

fn route_protocols(value: &Value) -> Vec<RouteProtocolProjection> {
    let Some((entry, Version::V2)) = router_entry(value, ROUTER_PROVIDER) else {
        return Vec::new();
    };
    let provider = entry
        .get("package")
        .and_then(Value::as_str)
        .and_then(RouteProtocol::from_package);
    let Some(models) = entry.get("models").and_then(Value::as_object) else {
        return Vec::new();
    };
    models
        .iter()
        // The wire decoder accepts only route slugs; one unrelated model key
        // must not invalidate the whole editor projection.
        .filter(|(route, _)| crate::control::slug(route))
        .filter_map(|(route, model)| {
            let model = model.as_object()?;
            // An explicit per-model package wins over the provider value even
            // when it is not a runtime this editor knows: that route is then
            // unknown/read-only, never misreported as the provider fallback.
            let protocol = match model.get("package") {
                Some(Value::String(package)) => RouteProtocol::from_package(package),
                Some(_) => None,
                None => provider,
            };
            Some(RouteProtocolProjection {
                route: route.clone(),
                protocol,
            })
        })
        .collect()
}

fn projection(baseline: &Baseline, undo_id: Option<String>) -> Result<ConfigProjection, Code> {
    let mut fields = vec![root_projection(baseline.value.get("model"))];
    let mut warnings = Vec::new();

    if baseline.value.get("small_model").is_some() {
        fields.push(model_projection(
            ModelField::SmallModel,
            baseline.value.get("small_model"),
            false,
            None,
        ));
    }

    let mut agent_ids = BTreeSet::new();
    for key in ["agent", "agents"] {
        if let Some(agents) = baseline.value.get(key) {
            match agents.as_object() {
                Some(agents) => agent_ids.extend(agents.keys().cloned()),
                None => warnings.push(format!("{key} 结构无法识别；Agent 模型未投影")),
            }
        }
    }
    for id in agent_ids {
        if !safe_agent_id(&id) {
            continue;
        }
        let field = ModelField::Agent {
            agent_id: id.clone(),
        };
        let Some((agent, source)) = agent_source(&baseline.value, &id) else {
            continue;
        };
        let Some(agent) = agent.as_object() else {
            fields.push(ModelProjection {
                field,
                value: None,
                editable: false,
                inherited: false,
                scope: None,
                input_limit: None,
                reason: Some("Agent 结构无法安全识别".into()),
            });
            continue;
        };
        let inherited = agent.get("model").is_none();
        let (value, supported, reason) = legacy_agent_model(agent, source);
        // In a V1 `agent` entry the variant is a separate, editable field. The
        // projection still shows the combined reference for display.
        let _ = &source;
        fields.push(ModelProjection {
            field,
            value,
            editable: supported,
            inherited,
            scope: agent_scope(agent),
            input_limit: None,
            reason: reason.map(str::to_string),
        });
    }
    fields.truncate(MAX_FIELDS);
    for field in &mut fields {
        field.input_limit = field
            .value
            .as_deref()
            .and_then(|value| model_input_limit(&baseline.value, value));
    }

    // `opencode_models` and `router_models` are the selectable declaration sets.
    // A reference that is only used by a model field stays in `fields` for
    // display but is not presented as if the file declared it.
    let opencode_models = opencode_declarations(&baseline.value);
    // Declarations are offered only for Router providers the file's own
    // enabled/disabled policy actually permits. A disabled pre-rename entry is
    // not rescued by a canonical `sluice` entry, and the reverse is also true.
    let declared: BTreeSet<String> = declared_router_refs(&baseline.value)
        .into_iter()
        .filter(|reference| {
            parse_router_ref(reference)
                .is_some_and(|reference| router_enabled(&baseline.value, reference.provider))
        })
        .collect();
    let mut router_models = declared.clone();
    if let Some(routes) = &baseline.core_routes {
        // Generated Core choices always name the canonical provider. Existing
        // pre-rename references stay readable through `declared`, but a new
        // pick never broadcasts an old alias or extends an old entry.
        if router_enabled(&baseline.value, ROUTER_PROVIDER) {
            for route in routes {
                if crate::control::slug(route) {
                    router_models.insert(format!("{ROUTER_PROVIDER}/{route}"));
                }
            }
        }
    }
    warnings.push("写入只对新开的会话和新的子 Agent 调用生效".into());
    if baseline.raw.is_none() {
        warnings.push("目标文件尚不存在；保存时将以私有权限创建".into());
    }
    let mut ready = false;
    let mut unreadable_policy = false;
    let mut disabled_ids: Vec<String> = Vec::new();
    for id in ROUTER_PROVIDERS {
        match router_policy_for(&baseline.value, id) {
            Some(false) => {
                disabled_ids.push(id.to_string());
                if router_entry(&baseline.value, id).is_some() {
                    warnings.push(format!("配置禁用了 {id}；不会写入或迁移到该 provider"));
                }
            }
            None => unreadable_policy = true,
            Some(true) => {
                // An existing entry can be extended; without one, Core routes
                // can still create the canonical entry.
                let creatable = id == ROUTER_PROVIDER && baseline.core_routes.is_some();
                if router_shape_for(&baseline.value, id) || creatable {
                    ready = true;
                }
            }
        }
    }
    if unreadable_policy {
        warnings.push(
            "enabled_providers 或 disabled_providers 结构无法识别；不会写入 router 配置".into(),
        );
        ready = false;
    } else if !ready
        && ROUTER_PROVIDERS
            .iter()
            .all(|id| !router_enabled(&baseline.value, id))
    {
        warnings.push("配置禁用了 ModelRouter provider；不会写入 router 配置".into());
    }
    Ok(ConfigProjection {
        target: baseline.target.clone(),
        baseline_id: baseline.id.clone(),
        exists: baseline.raw.is_some(),
        fields,
        opencode_models,
        router_models: router_models.into_iter().take(MAX_FIELDS).collect(),
        router_declared: declared.into_iter().take(MAX_FIELDS).collect(),
        router_disabled: disabled_ids,
        route_protocols: route_protocols(&baseline.value)
            .into_iter()
            .take(MAX_FIELDS)
            .collect(),
        router_ready: ready,
        warnings,
        undo_id,
    })
}

fn model_projection(
    field: ModelField,
    value: Option<&Value>,
    inherited: bool,
    scope: Option<AgentScope>,
) -> ModelProjection {
    let (value, editable, reason) = parse_model(value);
    ModelProjection {
        field,
        value,
        editable,
        inherited,
        scope,
        input_limit: None,
        reason: reason.map(str::to_string),
    }
}

fn root_projection(value: Option<&Value>) -> ModelProjection {
    model_projection(ModelField::Root, value, false, None)
}

fn field_key(field: &ModelField) -> String {
    match field {
        ModelField::Root => "root".into(),
        ModelField::SmallModel => "small_model".into(),
        ModelField::Agent { agent_id } => format!("agent:{agent_id}"),
    }
}

fn field_path(field: &ModelField, value: &Value) -> Vec<String> {
    match field {
        ModelField::Root => vec!["model".into()],
        ModelField::SmallModel => vec!["small_model".into()],
        ModelField::Agent { agent_id } => {
            let source = agent_source(value, agent_id)
                .map(|(_, source)| source)
                .unwrap_or("agents");
            vec![source.into(), agent_id.clone(), "model".into()]
        }
    }
}

fn get_path<'a>(value: &'a Value, path: &[String]) -> Option<&'a Value> {
    let mut current = value;
    for key in path {
        current = current.as_object()?.get(key)?;
    }
    Some(current)
}

fn path_label(path: &[String]) -> String {
    if path == ["model"] {
        return "根模型".into();
    }
    if path == ["small_model"] {
        return "根级小模型".into();
    }
    if path.len() == 3 && (path[0] == "agents" || path[0] == "agent") && path[2] == "model" {
        return format!("Agent {} 模型", path[1]);
    }
    if path.len() == 3 && (path[0] == "agents" || path[0] == "agent") && path[2] == "variant" {
        return format!("Agent {} variant", path[1]);
    }
    if path.len() >= 3 && path[0] == "providers" && ROUTER_PROVIDERS.contains(&path[1].as_str()) {
        let name = path[1].as_str();
        return match path.get(2).map(String::as_str) {
            Some("package") => format!("{name} 包"),
            Some("name") => format!("{name} 名称"),
            Some("settings") if path.get(3).is_some_and(|key| key == "baseURL") => {
                format!("{name} 接入地址")
            }
            Some("settings") if path.get(3).is_some_and(|key| key == "apiKey") => {
                format!("{name} 令牌引用（值不显示）")
            }
            Some("settings") if path.get(3).is_some_and(|key| key == "include") => {
                format!("{name} 响应 include")
            }
            Some("compatibility") if path.len() == 4 => {
                format!("{name} 兼容项 {}", path[3])
            }
            Some("headers") => format!("{name} 客户端标记"),
            Some("models") if path.len() == 4 => {
                format!("路由 {} 声明", path[3])
            }
            Some("models") if path.len() >= 5 => match path[4].as_str() {
                "name" => format!("路由 {} 名称", path[3]),
                "package" => format!("路由 {} 协议", path[3]),
                "limit" if path.len() == 6 => format!("路由 {} 的 {} 限制", path[3], path[5]),
                "limit" => format!("路由 {} 限制值", path[3]),
                "tool_call" => format!("路由 {} 工具调用能力", path[3]),
                "reasoning" => format!("路由 {} 推理能力", path[3]),
                "modalities" if path.len() == 6 => format!("路由 {} 的 {} 模态", path[3], path[5]),
                "modalities" => format!("路由 {} 输入输出模态", path[3]),
                "capabilities" if path.len() == 7 => format!("路由 {} 推理能力", path[3]),
                "capabilities" if path.len() == 6 => match path[5].as_str() {
                    "tools" => format!("路由 {} 工具调用能力", path[3]),
                    "input" => format!("路由 {} 输入模态", path[3]),
                    "output" => format!("路由 {} 输出模态", path[3]),
                    _ => format!("路由 {} 能力", path[3]),
                },
                "capabilities" => format!("路由 {} 能力", path[3]),
                _ => format!("路由 {} 字段", path[3]),
            },
            _ => format!("{name} 配置"),
        };
    }
    format!(
        "配置字段 {}",
        path.join(".").chars().take(200).collect::<String>()
    )
}

fn display_after(path: &[String], value: &Value) -> String {
    if path.last().is_some_and(|key| key == "apiKey") {
        return "令牌文件引用（值不显示）".into();
    }
    match value {
        Value::String(value) if value.len() <= 512 && !value.chars().any(char::is_control) => {
            value.clone()
        }
        Value::Number(number) => number.to_string(),
        Value::Bool(value) => value.to_string(),
        Value::Array(items) if items.is_empty() => "[]".into(),
        Value::Array(_) => "列表值已隐藏".into(),
        _ => "值已隐藏".into(),
    }
}

pub(super) fn preview_lines(changes: &[UndoField]) -> Vec<String> {
    let mut lines = Vec::new();
    for change in changes {
        let label = path_label(&change.path);
        lines.push(format!("- {label}：旧值不显示"));
        if let Some(after) = &change.after {
            lines.push(format!("+ {label}：{}", display_after(&change.path, after)));
        } else {
            lines.push(format!("+ {label}：删除该字段"));
        }
    }
    lines
}

fn undo_lines(fields: &[UndoField]) -> Vec<String> {
    let mut lines = Vec::new();
    for field in fields {
        let label = path_label(&field.path);
        if field.after.is_none() {
            lines.push(format!("- {label}：撤销本次写入并删除该字段"));
        } else {
            lines.push(format!("- {label}：撤销本次写入（旧值不显示）"));
        }
    }
    lines
}

fn validate_draft_revision(value: &str) -> Result<(), Code> {
    if value.is_empty() || value.len() > 256 || value.chars().any(char::is_control) {
        return Err(Code::ConfigInvalid);
    }
    Ok(())
}

fn validate_numeric(value: &str) -> Result<u64, Code> {
    if value.is_empty() || value.len() > 20 || value.starts_with('0') {
        return Err(Code::OpencodeConflict);
    }
    let number = value.parse::<u64>().map_err(|_| Code::OpencodeConflict)?;
    if number == 0 || number.to_string() != value {
        return Err(Code::OpencodeConflict);
    }
    Ok(number)
}

fn push_leaf(
    changes: &mut Vec<UndoField>,
    current: &Value,
    path: Vec<String>,
    after: Value,
) -> Result<(), Code> {
    if get_path(current, &path) == Some(&after) {
        return Ok(());
    }
    if changes.iter().any(|change| change.path == path) {
        return Err(Code::OpencodeConflict);
    }
    changes.push(UndoField {
        path: path.clone(),
        before: get_path(current, &path).cloned(),
        after: Some(after),
    });
    Ok(())
}

#[cfg(test)]
fn merge_router(current: &Value, provider: &Value) -> Result<Vec<UndoField>, Code> {
    merge_provider(current, provider, Version::V2, EntryOwnership::Absent)
}

#[cfg(test)]
fn merge_router_owned(current: &Value, provider: &Value) -> Result<Vec<UndoField>, Code> {
    merge_provider(current, provider, Version::V2, EntryOwnership::Proven)
}

// The published capability view is a boolean projection of the same routing
// document that backs the live snapshot endpoints. Only `text` and `text+image`
// input are understood; any other media name or shape is refused so an unknown
// capability is never written as an advertised one.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub(super) struct RouteCapabilities {
    tools: bool,
    images: bool,
    reasoning: bool,
}

fn media(value: Option<&Value>, input: bool, error: Code) -> Result<bool, Code> {
    let items = value.and_then(Value::as_array).ok_or(error)?;
    let mut names = Vec::with_capacity(items.len());
    for item in items {
        names.push(item.as_str().ok_or(error)?);
    }
    match (names.as_slice(), input) {
        (["text"], _) => Ok(false),
        (["text", "image"], true) => Ok(true),
        _ => Err(error),
    }
}

fn model_capabilities(
    model: &Map<String, Value>,
    version: Version,
    error: Code,
) -> Result<RouteCapabilities, Code> {
    match version {
        Version::V1 => {
            let modalities = model
                .get("modalities")
                .and_then(Value::as_object)
                .ok_or(error)?;
            media(modalities.get("output"), false, error)?;
            Ok(RouteCapabilities {
                tools: model
                    .get("tool_call")
                    .and_then(Value::as_bool)
                    .ok_or(error)?,
                images: media(modalities.get("input"), true, error)?,
                reasoning: model
                    .get("reasoning")
                    .and_then(Value::as_bool)
                    .ok_or(error)?,
            })
        }
        Version::V2 => {
            let capabilities = model
                .get("capabilities")
                .and_then(Value::as_object)
                .ok_or(error)?;
            let reasoning = capabilities
                .get("reasoning")
                .and_then(Value::as_object)
                .ok_or(error)?;
            media(capabilities.get("output"), false, error)?;
            Ok(RouteCapabilities {
                tools: capabilities
                    .get("tools")
                    .and_then(Value::as_bool)
                    .ok_or(error)?,
                images: media(capabilities.get("input"), true, error)?,
                reasoning: reasoning
                    .get("supported")
                    .and_then(Value::as_bool)
                    .ok_or(error)?,
            })
        }
    }
}

// Only these leaves are approved for a route; the generated fragment must
// state them explicitly (including false) and may not advertise other media.
fn capability_leaves(
    version: Version,
    model: &Map<String, Value>,
) -> Result<Vec<(Vec<String>, Value)>, Code> {
    let missing = Code::OpencodeUnsupported;
    model_capabilities(model, version, missing)?;
    match version {
        Version::V1 => {
            let modalities = model
                .get("modalities")
                .and_then(Value::as_object)
                .ok_or(missing)?;
            Ok(vec![
                (
                    vec!["tool_call".into()],
                    model.get("tool_call").cloned().ok_or(missing)?,
                ),
                (
                    vec!["reasoning".into()],
                    model.get("reasoning").cloned().ok_or(missing)?,
                ),
                (
                    vec!["modalities".into(), "input".into()],
                    modalities.get("input").cloned().ok_or(missing)?,
                ),
                (
                    vec!["modalities".into(), "output".into()],
                    modalities.get("output").cloned().ok_or(missing)?,
                ),
            ])
        }
        Version::V2 => {
            let capabilities = model
                .get("capabilities")
                .and_then(Value::as_object)
                .ok_or(missing)?;
            let reasoning = capabilities
                .get("reasoning")
                .and_then(Value::as_object)
                .ok_or(missing)?;
            Ok(vec![
                (
                    vec!["capabilities".into(), "tools".into()],
                    capabilities.get("tools").cloned().ok_or(missing)?,
                ),
                (
                    vec!["capabilities".into(), "input".into()],
                    capabilities.get("input").cloned().ok_or(missing)?,
                ),
                (
                    vec!["capabilities".into(), "output".into()],
                    capabilities.get("output").cloned().ok_or(missing)?,
                ),
                (
                    vec![
                        "capabilities".into(),
                        "reasoning".into(),
                        "supported".into(),
                    ],
                    reasoning.get("supported").cloned().ok_or(missing)?,
                ),
            ])
        }
    }
}

// Capability leaves are merged one by one. An existing parent that is not an
// object, or a leaf whose JSON kind differs from the approved value, would be
// retyped or replaced wholesale, so it is a conflict instead. Unrelated
// members and comments inside these containers are never rewritten.
fn capability_shape_conflict(
    existing: &Map<String, Value>,
    suffix: &[String],
    value: &Value,
) -> bool {
    let mut current = existing;
    for key in &suffix[..suffix.len() - 1] {
        match current.get(key) {
            None => return false,
            Some(Value::Object(next)) => current = next,
            Some(_) => return true,
        }
    }
    current
        .get(&suffix[suffix.len() - 1])
        .is_some_and(|old| std::mem::discriminant(old) != std::mem::discriminant(value))
}

struct GeneratedRouter<'a> {
    version: Version,
    name: &'a str,
    package: &'a str,
    options: &'a Map<String, Value>,
    marker_key: String,
    models: &'a Map<String, Value>,
}

fn validate_router_entry(
    entry: &Map<String, Value>,
    version: Version,
    package_key: &str,
) -> Result<(), Code> {
    if entry
        .get(package_key)
        .is_some_and(|value| !value.is_string())
    {
        return Err(Code::OpencodeConflict);
    }
    let options_key = version.options();
    if entry
        .get(options_key)
        .is_some_and(|value| !value.is_object())
    {
        return Err(Code::OpencodeConflict);
    }
    if let Some(options) = entry.get(options_key).and_then(Value::as_object) {
        for key in ["baseURL", "apiKey"] {
            if options.get(key).is_some_and(|value| !value.is_string()) {
                return Err(Code::OpencodeConflict);
            }
        }
    }
    let headers = match version {
        Version::V1 => entry
            .get("options")
            .and_then(|options| options.get("headers")),
        Version::V2 => entry.get("headers"),
    };
    if headers.is_some_and(|value| !value.is_object()) {
        return Err(Code::OpencodeConflict);
    }
    if let Some(headers) = headers.and_then(Value::as_object) {
        if marker_count(headers).len() > 1 {
            return Err(Code::OpencodeConflict);
        }
    }
    if let Some(models) = entry.get("models") {
        let models = models.as_object().ok_or(Code::OpencodeConflict)?;
        for (route, model) in models {
            if !crate::control::slug(route) {
                return Err(Code::OpencodeConflict);
            }
            let model = model.as_object().ok_or(Code::OpencodeConflict)?;
            if version == Version::V2
                && model
                    .get("package")
                    .is_some_and(|package| !package.is_string())
            {
                return Err(Code::OpencodeConflict);
            }
            if model
                .get("variants")
                .is_some_and(|variants| !valid_variants(variants, version))
            {
                return Err(Code::OpencodeConflict);
            }
        }
    }
    if version == Version::V2
        && entry
            .get("compatibility")
            .is_some_and(|value| !value.is_object())
    {
        return Err(Code::OpencodeConflict);
    }
    Ok(())
}

fn merge_router_entry(
    changes: &mut Vec<UndoField>,
    current: &Value,
    version: Version,
    id: &str,
    existing: Option<&Map<String, Value>>,
    generated: &GeneratedRouter<'_>,
) -> Result<(), Code> {
    let providers_key = version.providers();
    let (package_key, options_key) = match version {
        Version::V1 => ("npm", "options"),
        Version::V2 => ("package", "settings"),
    };
    // A new provider takes the CLI fragment's display name verbatim, so both
    // entry points produce the same provider. An existing name is user-owned
    // and is never rewritten by a sync.
    if existing.is_none() {
        push_leaf(
            changes,
            current,
            vec![providers_key.into(), id.into(), "name".into()],
            Value::String(generated.name.into()),
        )?;
        // With no route leaves to create the container, keep the CLI's empty map.
        if generated.models.is_empty() {
            push_leaf(
                changes,
                current,
                vec![providers_key.into(), id.into(), "models".into()],
                Value::Object(Map::new()),
            )?;
        }
    }
    let options = existing
        .and_then(|entry| entry.get(options_key))
        .and_then(Value::as_object);
    let headers = match version {
        Version::V1 => options.and_then(|options| options.get("headers")),
        Version::V2 => existing.and_then(|entry| entry.get("headers")),
    }
    .and_then(Value::as_object);
    let models = existing
        .and_then(|entry| entry.get("models"))
        .and_then(Value::as_object);
    let existing_package = existing
        .and_then(|entry| entry.get(package_key))
        .and_then(Value::as_str);
    let next_package = if version == Version::V1 && generated.version == Version::V2 {
        if existing_package.is_some_and(|package| package != V1_PACKAGE) {
            return Err(Code::OpencodeConflict);
        }
        Some(V1_PACKAGE)
    } else if version == Version::V2
        && generated.package == PACKAGE
        && existing_package == Some(CHAT_PACKAGE)
    {
        None
    } else {
        Some(generated.package)
    };
    if let Some(next_package) = next_package {
        push_leaf(
            changes,
            current,
            vec![providers_key.into(), id.into(), package_key.into()],
            Value::String(next_package.into()),
        )?;
    }
    for key in ["baseURL", "apiKey"] {
        let value = generated
            .options
            .get(key)
            .and_then(Value::as_str)
            .ok_or(Code::OpencodeUnsupported)?;
        push_leaf(
            changes,
            current,
            vec![
                providers_key.into(),
                id.into(),
                options_key.into(),
                key.into(),
            ],
            Value::String(value.into()),
        )?;
        // V1 can also declare its endpoint as `api`. Leave the spelling in
        // place, but prevent a stale alias taking precedence on reload.
        if version == Version::V1 && key == "baseURL" {
            if let Some(api) = existing.and_then(|entry| entry.get("api")) {
                if !api.is_string() {
                    return Err(Code::OpencodeConflict);
                }
                push_leaf(
                    changes,
                    current,
                    vec![providers_key.into(), id.into(), "api".into()],
                    Value::String(value.into()),
                )?;
            }
        }
    }
    // Request-shaping members such as `include` and `compatibility` are left
    // exactly as the user wrote them: Core now accepts the standard Responses
    // cache fields, so this writer no longer seeds a disabling overlay.
    let header_path = match version {
        Version::V1 => vec![
            providers_key.into(),
            id.into(),
            options_key.into(),
            "headers".into(),
        ],
        Version::V2 => vec![providers_key.into(), id.into(), "headers".into()],
    };
    if let Some(headers) = headers {
        let markers = marker_count(headers);
        if let Some(key) = markers.first() {
            if headers.get(key).and_then(Value::as_str) != Some("opencode") {
                let mut path = header_path.clone();
                path.push(key.clone());
                push_leaf(changes, current, path, Value::String("opencode".into()))?;
            }
        } else {
            let mut path = header_path.clone();
            path.push(generated.marker_key.clone());
            push_leaf(changes, current, path, Value::String("opencode".into()))?;
        }
    } else {
        let mut path = header_path;
        path.push(generated.marker_key.clone());
        push_leaf(changes, current, path, Value::String("opencode".into()))?;
    }

    for (route, generated_model) in generated.models {
        if !crate::control::slug(route) {
            return Err(Code::OpencodeUnsupported);
        }
        let generated_model = generated_model
            .as_object()
            .ok_or(Code::OpencodeUnsupported)?;
        let name = generated_model
            .get("name")
            .and_then(Value::as_str)
            .ok_or(Code::OpencodeUnsupported)?;
        let limit = parse_limit(
            generated_model
                .get("limit")
                .and_then(Value::as_object)
                .ok_or(Code::OpencodeUnsupported)?,
            Code::OpencodeUnsupported,
        )?;
        let existing_model = models.and_then(|models| models.get(route));
        let existing_model = match existing_model {
            Some(existing) => Some(existing.as_object().ok_or(Code::OpencodeConflict)?),
            None => None,
        };
        if let Some(existing_model) = existing_model {
            if existing_model
                .get("name")
                .is_some_and(|value| !value.is_string())
            {
                return Err(Code::OpencodeConflict);
            }
            if let Some(existing_limit) = existing_model.get("limit") {
                let existing_limit = existing_limit.as_object().ok_or(Code::OpencodeConflict)?;
                // The live view no longer declares the optional input limit.
                // Keeping a previously written value would silently preserve a
                // budget that the current Core cannot attest.
                if limit.input.is_none() && existing_limit.contains_key("input") {
                    return Err(Code::OpencodeConflict);
                }
            }
        }
        let converted;
        let capability_model = if version == Version::V1 && generated.version == Version::V2 {
            let caps = model_capabilities(generated_model, Version::V2, Code::OpencodeUnsupported)?;
            converted = json!({
                "tool_call": caps.tools, "reasoning": caps.reasoning,
                "modalities": {"input": if caps.images { json!(["text", "image"]) } else { json!(["text"]) }, "output": ["text"]}
            });
            converted.as_object().ok_or(Code::OpencodeUnsupported)?
        } else {
            generated_model
        };
        let capabilities = capability_leaves(version, capability_model)?;
        push_leaf(
            changes,
            current,
            vec![
                providers_key.into(),
                id.into(),
                "models".into(),
                route.clone(),
                "name".into(),
            ],
            Value::String(name.into()),
        )?;
        if version == Version::V2 && generated.version == Version::V2 {
            if let Some(value) = generated_model.get("package") {
                let package = value.as_str().ok_or(Code::OpencodeUnsupported)?;
                if !recognized_package(package) {
                    return Err(Code::OpencodeUnsupported);
                }
                let existing_package = existing_model.and_then(|model| model.get("package"));
                if let Some(existing) = existing_package {
                    // A per-route choice made through the settings page is
                    // durable: a later provider-fragment sync only seeds a
                    // missing package and never overwrites a recognized one.
                    if !existing.as_str().is_some_and(recognized_package) {
                        return Err(Code::OpencodeConflict);
                    }
                } else if existing_model.is_none() {
                    // Seed only a route this sync introduces. An existing route
                    // that inherits the provider package keeps that inheritance:
                    // writing Core's current default would silently change its
                    // runtime, including after a deliberate protocol reset.
                    push_leaf(
                        changes,
                        current,
                        vec![
                            providers_key.into(),
                            id.into(),
                            "models".into(),
                            route.clone(),
                            "package".into(),
                        ],
                        Value::String(package.into()),
                    )?;
                }
            }
        }
        let mut leaves = vec![("context", limit.context)];
        if let Some(input) = limit.input {
            leaves.push(("input", input));
        }
        leaves.push(("output", limit.output));
        for (key, value) in leaves {
            push_leaf(
                changes,
                current,
                vec![
                    providers_key.into(),
                    id.into(),
                    "models".into(),
                    route.clone(),
                    "limit".into(),
                    key.into(),
                ],
                json!(value),
            )?;
        }
        for (suffix, value) in capabilities {
            if existing_model
                .is_some_and(|existing| capability_shape_conflict(existing, &suffix, &value))
            {
                return Err(Code::OpencodeConflict);
            }
            let mut path = vec![
                providers_key.into(),
                id.into(),
                "models".into(),
                route.clone(),
            ];
            path.extend(suffix);
            push_leaf(changes, current, path, value)?;
        }
    }
    Ok(())
}

// Merge only the approved generated provider leaves. Unknown provider members,
// custom headers, extra models/variants and comments stay byte-for-byte intact.
pub(super) fn merge_provider(
    current: &Value,
    provider: &Value,
    version: Version,
    ownership: EntryOwnership,
) -> Result<Vec<UndoField>, Code> {
    check_router_policy(current, ROUTER_PROVIDER)?;
    // A native entry shadows the v1 entry for the same id within one file. An
    // entry for the new id in the other map is either third-party
    // config we would shadow or a write record we cannot prove; both refuse.
    let other_key = match version {
        Version::V1 => "providers",
        Version::V2 => "provider",
    };
    if let Some(other) = current.get(other_key) {
        let other = other.as_object().ok_or(Code::OpencodeConflict)?;
        if other.contains_key(ROUTER_PROVIDER) {
            return Err(Code::OpencodeConflict);
        }
    }
    let generated = provider.as_object().ok_or(Code::OpencodeConflict)?;
    let (package_key, options_key) = match version {
        Version::V1 => ("npm", "options"),
        Version::V2 => ("package", "settings"),
    };
    let generated_name = generated
        .get("name")
        .and_then(Value::as_str)
        .ok_or(Code::OpencodeUnsupported)?;
    let generated_package = generated
        .get(package_key)
        .and_then(Value::as_str)
        .ok_or(Code::OpencodeUnsupported)?;
    let supported = match version {
        Version::V1 => generated_package == V1_PACKAGE,
        Version::V2 => recognized_package(generated_package),
    };
    if !supported {
        return Err(Code::OpencodeUnsupported);
    }
    let generated_options = generated
        .get(options_key)
        .and_then(Value::as_object)
        .ok_or(Code::OpencodeUnsupported)?;
    let generated_headers = match version {
        Version::V1 => generated_options.get("headers"),
        Version::V2 => generated.get("headers"),
    }
    .and_then(Value::as_object)
    .ok_or(Code::OpencodeUnsupported)?;
    let marker_key = {
        let markers = marker_count(generated_headers);
        if markers.len() != 1
            || generated_headers.get(&markers[0]).and_then(Value::as_str) != Some("opencode")
        {
            return Err(Code::OpencodeUnsupported);
        }
        markers[0].clone()
    };
    let generated_models = generated
        .get("models")
        .and_then(Value::as_object)
        .ok_or(Code::OpencodeUnsupported)?;
    let generated = GeneratedRouter {
        version,
        name: generated_name,
        package: generated_package,
        options: generated_options,
        marker_key,
        models: generated_models,
    };
    let providers_key = version.providers();
    let providers = match current.get(providers_key) {
        Some(value) => Some(value.as_object().ok_or(Code::OpencodeConflict)?),
        None => None,
    };
    let new_entry = providers
        .and_then(|providers| providers.get(ROUTER_PROVIDER))
        .map(|value| value.as_object().ok_or(Code::OpencodeConflict))
        .transpose()?;
    if let Some(entry) = new_entry {
        if ownership != EntryOwnership::Proven {
            return Err(Code::OpencodeConflict);
        }
        validate_router_entry(entry, version, package_key)?;
    }
    // Only the canonical entry is ever written. Pre-rename entries and every
    // existing default, agent or model reference stay byte-for-byte untouched;
    // a future one-time manual script owns that migration.
    let mut changes = Vec::new();
    merge_router_entry(
        &mut changes,
        current,
        version,
        ROUTER_PROVIDER,
        new_entry,
        &generated,
    )?;
    Ok(changes)
}

fn route_routes(provider: &Value) -> Result<BTreeSet<String>, Code> {
    let models = provider
        .get("models")
        .and_then(Value::as_object)
        .ok_or(Code::OpencodeUnsupported)?;
    let mut routes = BTreeSet::new();
    for route in models.keys() {
        if !crate::control::slug(route) {
            return Err(Code::OpencodeUnsupported);
        }
        routes.insert(route.clone());
    }
    Ok(routes)
}

fn route_needed(baseline: &Baseline, edits: &[ModelEdit], sync_router: bool) -> Result<bool, Code> {
    let projected = projection(baseline, None)?;
    let router_ready = projected.router_ready;
    let fields: BTreeMap<_, _> = projected
        .fields
        .into_iter()
        .map(|field| (field_key(&field.field), field))
        .collect();
    let mut needed = sync_router;
    let mut seen = BTreeSet::new();
    for edit in edits {
        let key = field_key(&edit.field);
        if !seen.insert(key.clone()) {
            return Err(Code::ConfigInvalid);
        }
        let current = fields.get(&key).ok_or(Code::OpencodeUnsupported)?;
        if !current.editable {
            return Err(Code::OpencodeUnsupported);
        }
        if current.value == edit.value {
            continue;
        }
        if let Some(value) = &edit.value {
            if !safe_model_ref(value) {
                return Err(Code::OpencodeUnsupported);
            }
            if let Some(reference) = parse_router_ref(value) {
                // The edit options and the write both judge the reference's real
                // provider ID: a canonical entry never rescues a disabled
                // pre-rename entry, and the reverse is also true.
                if !router_enabled(&baseline.value, reference.provider) {
                    return Err(Code::OpencodeConflict);
                }
                if !router_ready {
                    return Err(Code::OpencodeConflict);
                }
                if !router_ref_declared(&baseline.value, &reference) {
                    // A route declaration carries no variant definitions, so a
                    // missing variant cannot be repaired by sync.
                    if reference.variant.is_some() {
                        return Err(Code::OpencodeConflict);
                    }
                    // Only the canonical entry may be created or extended. A
                    // pre-rename entry stays readable; this writer never
                    // extends it.
                    if is_legacy_router(reference.provider)
                        || (router_entry(&baseline.value, reference.provider).is_none()
                            && baseline.core_routes.is_none())
                    {
                        return Err(Code::OpencodeConflict);
                    }
                    needed = true;
                }
            }
        }
    }
    Ok(needed)
}

// A route chosen from the live Core that the file does not declare needs a
// declaration in the same Router entry the reference names. Extending that
// existing entry (including the retained legacy provider) writes only the new
// route; the canonical upgrade is left to the explicit provider flow, so a
// model pick does not create a second entry or rewrite unrelated references.
// Convert one live Core route declaration into the shape the target entry's
// version uses. V1 keeps tool_call/reasoning/modalities; V2 keeps capabilities.
fn route_declaration(version: Version, route: &Map<String, Value>) -> Result<Value, Code> {
    let missing = Code::OpencodeConflict;
    if version == Version::V2 {
        return Ok(Value::Object(route.clone()));
    }
    let caps = model_capabilities(route, Version::V2, missing)?;
    let limit = route
        .get("limit")
        .and_then(Value::as_object)
        .ok_or(missing)?;
    let name = route.get("name").and_then(Value::as_str).ok_or(missing)?;
    Ok(json!({
        "name": name,
        "limit": limit,
        "tool_call": caps.tools,
        "reasoning": caps.reasoning,
        "modalities": {
            "input": if caps.images { json!(["text", "image"]) } else { json!(["text"]) },
            "output": ["text"]
        }
    }))
}

// A route chosen from the live Core that the file does not declare is appended
// to the existing Router entry the reference names. Only the route declaration
// is added: no package, endpoint, key, header or compatibility leaf is ever
// rewritten here, and any disagreement with the live Core is a conflict that
// belongs in the independent provider flow instead.
fn merge_declared_route(
    changes: &mut Vec<UndoField>,
    current: &Value,
    generated: &Value,
    reference: &RouterRef<'_>,
    ownership: EntryOwnership,
) -> Result<(), Code> {
    let (entry, version) =
        router_entry(current, reference.provider).ok_or(Code::OpencodeConflict)?;
    // A canonical entry that this software did not write may belong to another
    // owner; only the retained legacy entry is safe to extend without a record.
    if reference.provider == ROUTER_PROVIDER && ownership != EntryOwnership::Proven {
        return Err(Code::OpencodeConflict);
    }
    let package_key = match version {
        Version::V1 => "npm",
        Version::V2 => "package",
    };
    validate_router_entry(entry, version, package_key)?;
    let options_key = version.options();
    let existing_options = entry.get(options_key).and_then(Value::as_object);
    let live_options = generated
        .get("settings")
        .and_then(Value::as_object)
        .ok_or(Code::OpencodeConflict)?;
    for key in ["baseURL", "apiKey"] {
        let live = live_options
            .get(key)
            .and_then(Value::as_str)
            .ok_or(Code::OpencodeConflict)?;
        if existing_options
            .and_then(|options| options.get(key))
            .and_then(Value::as_str)
            != Some(live)
        {
            return Err(Code::OpencodeConflict);
        }
    }
    let live_package = generated
        .get("package")
        .and_then(Value::as_str)
        .ok_or(Code::OpencodeConflict)?;
    if !recognized_package(live_package) {
        return Err(Code::OpencodeConflict);
    }
    // The package is never rewritten. Any package this editor recognizes may
    // keep running; an absent or unknown one is a conflict.
    let existing_package = entry.get(package_key).and_then(Value::as_str);
    let package_agrees = existing_package.is_some_and(|package| match version {
        Version::V1 => package == V1_PACKAGE,
        Version::V2 => recognized_package(package),
    });
    if !package_agrees {
        return Err(Code::OpencodeConflict);
    }
    let live_headers = generated
        .get("headers")
        .and_then(Value::as_object)
        .ok_or(Code::OpencodeConflict)?;
    if marker_count(live_headers).len() != 1
        || live_headers
            .get(&marker_count(live_headers)[0])
            .and_then(Value::as_str)
            != Some("opencode")
    {
        return Err(Code::OpencodeConflict);
    }
    let existing_headers = match version {
        Version::V1 => existing_options.and_then(|options| options.get("headers")),
        Version::V2 => entry.get("headers"),
    }
    .and_then(Value::as_object);
    if let Some(headers) = existing_headers {
        let markers = marker_count(headers);
        if markers.len() > 1
            || markers.first().is_some_and(|marker| {
                headers.get(marker).and_then(Value::as_str) != Some("opencode")
            })
        {
            return Err(Code::OpencodeConflict);
        }
    }
    // Request-shaping members are user-owned: this append-only path neither
    // reads nor rewrites `include` or `compatibility`, so an explicit legacy
    // value is preserved byte-for-byte.
    let live_models = generated
        .get("models")
        .and_then(Value::as_object)
        .ok_or(Code::OpencodeConflict)?;
    let live_route = live_models
        .get(reference.route)
        .and_then(Value::as_object)
        .ok_or(Code::OpencodeConflict)?;
    let declaration = route_declaration(version, live_route)?;
    let existing_models = entry.get("models").and_then(Value::as_object);
    if let Some(existing) = existing_models.and_then(|models| models.get(reference.route)) {
        // Already declared: keep it untouched. Re-picking it in another row
        // must not produce a second write of the same leaf. The model package
        // is an independent per-route choice (including a route written before
        // per-route packages existed and still inheriting the provider), so it
        // never has to agree with Core's current default here.
        let mut expected = declaration.clone();
        let mut actual = existing.clone();
        if version == Version::V2 {
            if existing
                .get("package")
                .is_some_and(|package| !package.as_str().is_some_and(recognized_package))
            {
                return Err(Code::OpencodeConflict);
            }
            if let Some(object) = expected.as_object_mut() {
                object.remove("package");
            }
            if let Some(object) = actual.as_object_mut() {
                object.remove("package");
            }
        }
        return if actual == expected {
            Ok(())
        } else {
            Err(Code::OpencodeConflict)
        };
    }
    changes.push(UndoField {
        path: vec![
            version.providers().into(),
            reference.provider.into(),
            "models".into(),
            reference.route.into(),
        ],
        before: None,
        after: Some(declaration),
    });
    Ok(())
}

#[derive(Clone, Debug)]
struct ChosenRoute {
    provider: &'static str,
    route: String,
}

// Create the canonical Router entry in the file's own provider version. Only
// the picked routes are written; no reference is rewritten and no existing
// entry is replaced.
fn create_router_entry(
    changes: &mut Vec<UndoField>,
    current: &Value,
    generated: &Value,
    version: Version,
    routes: &BTreeSet<String>,
) -> Result<(), Code> {
    let other_key = match version {
        Version::V1 => "providers",
        Version::V2 => "provider",
    };
    if let Some(other) = current.get(other_key) {
        let other = other.as_object().ok_or(Code::OpencodeConflict)?;
        if other.contains_key(ROUTER_PROVIDER) {
            return Err(Code::OpencodeConflict);
        }
    }
    let options = generated
        .get("settings")
        .and_then(Value::as_object)
        .ok_or(Code::OpencodeConflict)?;
    let headers = generated
        .get("headers")
        .and_then(Value::as_object)
        .ok_or(Code::OpencodeConflict)?;
    let markers = marker_count(headers);
    if markers.len() != 1 || headers.get(&markers[0]).and_then(Value::as_str) != Some("opencode") {
        return Err(Code::OpencodeConflict);
    }
    let name = generated
        .get("name")
        .and_then(Value::as_str)
        .ok_or(Code::OpencodeConflict)?;
    let package = generated
        .get("package")
        .and_then(Value::as_str)
        .ok_or(Code::OpencodeConflict)?;
    if !recognized_package(package) {
        return Err(Code::OpencodeConflict);
    }
    let models = generated
        .get("models")
        .and_then(Value::as_object)
        .ok_or(Code::OpencodeConflict)?;
    let selected: Map<String, Value> = routes
        .iter()
        .filter_map(|route| {
            models
                .get(route)
                .map(|model| (route.clone(), model.clone()))
        })
        .collect();
    if selected.len() != routes.len() {
        return Err(Code::OpencodeConflict);
    }
    let generated = GeneratedRouter {
        // The live fragment is native V2; merge_router_entry converts package
        // and capabilities when the target entry is V1.
        version: Version::V2,
        name,
        package,
        options,
        marker_key: markers[0].clone(),
        models: &selected,
    };
    merge_router_entry(changes, current, version, ROUTER_PROVIDER, None, &generated)
}

fn approve_auto(
    baseline: &Baseline,
    projected: &BTreeMap<String, ModelProjection>,
    edits: &[ModelEdit],
    auto: &[AutoEdit],
) -> Result<Vec<AutoBinding>, Code> {
    let mut approved = Vec::with_capacity(auto.len());
    let mut seen = BTreeSet::new();
    for binding in auto {
        let ModelField::Agent { agent_id } = &binding.field else {
            return Err(Code::OpencodeUnsupported);
        };
        if !safe_agent_id(agent_id) || !seen.insert(agent_id.clone()) {
            return Err(Code::ConfigInvalid);
        }
        let key = field_key(&binding.field);
        let current = projected.get(&key).ok_or(Code::OpencodeUnsupported)?;
        if !current.editable {
            return Err(Code::OpencodeUnsupported);
        }
        // The binding is approved only when the file value after this same
        // preview is exactly the Router reference. The fallback is a GUI
        // setting; Native never accepts an arbitrary second model field here.
        let after = edits
            .iter()
            .find(|edit| field_key(&edit.field) == key)
            .map(|edit| edit.value.clone())
            .unwrap_or_else(|| current.value.clone());
        if after.as_deref() != Some(binding.router.as_str()) {
            return Err(Code::OpencodeUnsupported);
        }
        let Some(route) = quota_route_id(&binding.router) else {
            return Err(Code::OpencodeUnsupported);
        };
        let Some(reference) = parse_router_ref(&binding.router) else {
            return Err(Code::OpencodeUnsupported);
        };
        if !crate::control::slug(&route)
            || !router_enabled(&baseline.value, reference.provider)
            || !quota_is_opencode_ref(&binding.fallback)
        {
            return Err(Code::OpencodeUnsupported);
        }
        if binding.router == binding.fallback {
            return Err(Code::OpencodeUnsupported);
        }
        let Some((agent, source)) = agent_source(&baseline.value, agent_id) else {
            return Err(Code::OpencodeUnsupported);
        };
        if !agent.is_object() {
            return Err(Code::OpencodeUnsupported);
        }
        // A V1 `agent` keeps `variant` in a separate field. Automatic switching
        // may change only `model`, so the fallback must keep the Router
        // reference's variant exactly; otherwise enabling and writing both
        // fail closed instead of editing a second field.
        if source == "agent" {
            let (_, router_variant) = split_model_variant(&binding.router);
            let (_, fallback_variant) = split_model_variant(&binding.fallback);
            if router_variant != fallback_variant {
                return Err(Code::OpencodeUnsupported);
            }
        }
        approved.push(AutoBinding {
            agent_id: agent_id.clone(),
            before: current.value.clone(),
            router: binding.router.clone(),
            fallback: binding.fallback.clone(),
        });
    }
    Ok(approved)
}

fn apply_route_protocols(
    changes: &mut Vec<UndoField>,
    current: &Value,
    protocols: &[RouteProtocolEdit],
) -> Result<(), Code> {
    if protocols.is_empty() {
        return Ok(());
    }
    if !router_enabled(current, ROUTER_PROVIDER) {
        return Err(Code::OpencodeConflict);
    }
    let Some((entry, Version::V2)) = router_entry(current, ROUTER_PROVIDER) else {
        // V1 has no per-model runtime field and stays byte-for-byte unchanged.
        return Err(Code::OpencodeUnsupported);
    };
    let provider_package = entry
        .get("package")
        .and_then(Value::as_str)
        .and_then(RouteProtocol::from_package);
    let models = entry
        .get("models")
        .and_then(Value::as_object)
        .ok_or(Code::OpencodeConflict)?;
    let mut seen = BTreeSet::new();
    for edit in protocols {
        if !crate::control::slug(&edit.route) || !seen.insert(edit.route.as_str()) {
            return Err(Code::OpencodeUnsupported);
        }
        let model = models
            .get(&edit.route)
            .and_then(Value::as_object)
            .ok_or(Code::OpencodeConflict)?;
        if let Some(package) = model.get("package") {
            let package = package.as_str().ok_or(Code::OpencodeConflict)?;
            if RouteProtocol::from_package(package).is_none() {
                return Err(Code::OpencodeConflict);
            }
        }
        // Selecting the provider package removes the override so a later
        // provider-level change stays authoritative; other picks write one
        // leaf. The package is never inherited from an unknown value.
        let after = if provider_package == Some(edit.protocol) {
            None
        } else {
            Some(Value::String(edit.protocol.package().into()))
        };
        let path = vec![
            "providers".into(),
            ROUTER_PROVIDER.into(),
            "models".into(),
            edit.route.clone(),
            "package".into(),
        ];
        let before = get_path(current, &path).cloned();
        if before == after {
            continue;
        }
        changes.push(UndoField {
            path,
            before,
            after,
        });
    }
    Ok(())
}

#[cfg(test)]
fn build_edit_plan(
    baseline: &Baseline,
    plan_id: String,
    draft_revision: String,
    edits: &[ModelEdit],
    sync_router: bool,
    route: Option<&RouteBinding>,
    ownership: EntryOwnership,
) -> Result<(Plan, ConfigPreview), Code> {
    build_edit_plan_ext(
        baseline,
        plan_id,
        draft_revision,
        edits,
        sync_router,
        route,
        ownership,
        &[],
        &[],
    )
}

#[allow(clippy::too_many_arguments)]
fn build_edit_plan_ext(
    baseline: &Baseline,
    plan_id: String,
    draft_revision: String,
    edits: &[ModelEdit],
    sync_router: bool,
    route: Option<&RouteBinding>,
    ownership: EntryOwnership,
    auto: &[AutoEdit],
    protocols: &[RouteProtocolEdit],
) -> Result<(Plan, ConfigPreview), Code> {
    if edits.len() > MAX_EDITS || auto.len() > MAX_EDITS || protocols.len() > MAX_EDITS {
        return Err(Code::ConfigInvalid);
    }
    let projected = projection(baseline, None)?;
    let mut by_field: BTreeMap<String, ModelProjection> = projected
        .fields
        .into_iter()
        .map(|field| (field_key(&field.field), field))
        .collect();
    let approved_auto = approve_auto(baseline, &by_field, edits, auto)?;
    let mut keys = BTreeSet::new();
    let mut changes = Vec::<UndoField>::new();
    let mut limit_lines = Vec::new();
    let mut chosen_routes = Vec::new();
    let mut sibling_ids = BTreeSet::new();
    for edit in edits {
        let key = field_key(&edit.field);
        if !keys.insert(key.clone()) {
            return Err(Code::ConfigInvalid);
        }
        let current = by_field.remove(&key).ok_or(Code::OpencodeUnsupported)?;
        if !current.editable {
            return Err(Code::OpencodeUnsupported);
        }
        if current.value == edit.value {
            continue;
        }
        if edit
            .value
            .as_deref()
            .is_some_and(|value| !safe_model_ref(value))
        {
            return Err(Code::OpencodeUnsupported);
        }
        let path = field_path(&edit.field, &baseline.value);
        if let Some(reference) = edit.value.as_deref().and_then(parse_router_ref) {
            sibling_ids.insert(reference.provider);
            // Policy is evaluated for the reference's real provider ID, not a
            // canonical alias.
            if !router_enabled(&baseline.value, reference.provider) {
                return Err(Code::OpencodeConflict);
            }
            if !router_ref_declared(&baseline.value, &reference) && !projected.router_ready {
                return Err(Code::OpencodeConflict);
            }
            if !router_ref_declared(&baseline.value, &reference) {
                if reference.variant.is_some() {
                    return Err(Code::OpencodeConflict);
                }
                if is_legacy_router(reference.provider)
                    || (router_entry(&baseline.value, reference.provider).is_none()
                        && baseline.core_routes.is_none())
                {
                    return Err(Code::OpencodeConflict);
                }
                let binding = route.ok_or(Code::ConnectFailed)?;
                if !binding.routes.contains(reference.route) {
                    return Err(Code::OpencodeConflict);
                }
                if !chosen_routes.iter().any(|chosen: &ChosenRoute| {
                    chosen.provider == ROUTER_PROVIDER && chosen.route == reference.route
                }) {
                    chosen_routes.push(ChosenRoute {
                        provider: ROUTER_PROVIDER,
                        route: reference.route.to_owned(),
                    });
                }
            }
        }
        let next_limit = edit
            .value
            .as_deref()
            .and_then(|value| model_input_limit(&baseline.value, value))
            .or_else(|| {
                route.and_then(|binding| {
                    edit.value
                        .as_deref()
                        .and_then(|value| binding_input_limit(binding, value))
                })
            });
        if current.input_limit != next_limit
            && (current.input_limit.is_some() || next_limit.is_some())
        {
            limit_lines.push(format!(
                "- {} 输入上限：{} → {}",
                path_label(&path),
                current
                    .input_limit
                    .map_or_else(|| "未声明".into(), limit_text),
                next_limit.map_or_else(|| "未声明".into(), limit_text),
            ));
        }
        let mut target_path = path.clone();
        let mut after_value = edit.value.clone();
        let mut variant_change = None;
        if let ModelField::Agent { agent_id } = &edit.field {
            // A V1 `agent` entry keeps `variant` in its own field. The reference
            // is written without `#`, whether or not the key existed before.
            if let Some((agent, "agent")) = agent_source(&baseline.value, agent_id) {
                if let Some(agent) = agent.as_object() {
                    if agent
                        .get("variant")
                        .is_none_or(|variant| variant.is_string())
                    {
                        let (model, variant) = edit
                            .value
                            .as_deref()
                            .map(split_model_variant)
                            .unwrap_or((None, None));
                        after_value = model.map(str::to_owned);
                        variant_change = Some(variant.map(str::to_owned));
                    }
                }
            }
        }
        match after_value {
            Some(value) => {
                if get_path(&baseline.value, &target_path) != Some(&Value::String(value.clone())) {
                    changes.push(UndoField {
                        path: target_path.clone(),
                        before: get_path(&baseline.value, &target_path).cloned(),
                        after: Some(Value::String(value)),
                    });
                }
            }
            None => {
                if get_path(&baseline.value, &target_path).is_some() {
                    changes.push(UndoField {
                        path: target_path.clone(),
                        before: get_path(&baseline.value, &target_path).cloned(),
                        after: None,
                    });
                }
            }
        }
        if let Some(variant) = variant_change {
            target_path[2] = "variant".into();
            let before = get_path(&baseline.value, &target_path).cloned();
            let after = variant.map(Value::String);
            if before != after {
                changes.push(UndoField {
                    path: target_path,
                    before,
                    after,
                });
            }
        }
    }
    let protocol_changes = {
        let mut changes = Vec::new();
        apply_route_protocols(&mut changes, &baseline.value, protocols)?;
        changes
    };
    let protocol_changed = !protocol_changes.is_empty();
    for change in protocol_changes {
        if changes.iter().any(|existing| existing.path == change.path) {
            return Err(Code::OpencodeConflict);
        }
        changes.push(change);
    }
    // Only routes the user actually picked are declared here. This path is
    // append-only: it never rewrites the provider's package, endpoint, key,
    // headers or compatibility. The explicit full-provider upgrade (legacy
    // `sync_router` wire callers) keeps its own broader merge.
    let mut written_ids: Vec<&'static str> = Vec::new();
    if sync_router {
        let binding = route.ok_or(Code::ConnectFailed)?;
        let merged = merge_provider(&baseline.value, &binding.provider, Version::V2, ownership)?;
        written_ids.push(ROUTER_PROVIDER);
        for change in merged {
            if changes.iter().any(|existing| existing.path == change.path) {
                return Err(Code::OpencodeConflict);
            }
            changes.push(change);
        }
    } else if !chosen_routes.is_empty() {
        let binding = route.ok_or(Code::ConnectFailed)?;
        // Group picked routes per provider so one provider gets one merge pass.
        let mut by_provider: BTreeMap<&'static str, BTreeSet<String>> = BTreeMap::new();
        for chosen in &chosen_routes {
            by_provider
                .entry(chosen.provider)
                .or_default()
                .insert(chosen.route.clone());
        }
        for (provider, routes) in by_provider {
            let mut merged = Vec::new();
            if router_entry(&baseline.value, provider).is_some() {
                for route in &routes {
                    let reference = RouterRef {
                        provider,
                        route,
                        variant: None,
                    };
                    merge_declared_route(
                        &mut merged,
                        &baseline.value,
                        &binding.provider,
                        &reference,
                        ownership,
                    )?;
                }
            } else {
                create_router_entry(
                    &mut merged,
                    &baseline.value,
                    &binding.provider,
                    file_version(&baseline.value),
                    &routes,
                )?;
            }
            written_ids.push(provider);
            for change in merged {
                if changes.iter().any(|existing| existing.path == change.path) {
                    return Err(Code::OpencodeConflict);
                }
                changes.push(change);
            }
        }
    }
    if protocol_changed {
        written_ids.push(ROUTER_PROVIDER);
    }
    if !chosen_routes.is_empty() {
        written_ids.extend(chosen_routes.iter().map(|chosen| chosen.provider));
        written_ids.sort();
        written_ids.dedup();
    }
    if changes.is_empty() && approved_auto.is_empty() {
        return Err(Code::OpencodeUnsupported);
    }
    if changes.len() > MAX_CHANGES {
        return Err(Code::TooLarge);
    }
    sibling_ids.extend(written_ids.iter().copied());
    let sibling = sibling_guard_with(&baseline.target, |value| {
        if sync_router {
            check_sibling_config(value)?;
        }
        check_edit_sibling(value, &changes, &sibling_ids)
    })?;
    let raw = baseline.raw.as_deref().unwrap_or(NEW_FILE);
    let field_changes: Vec<FieldChange> = changes
        .iter()
        .map(|change| FieldChange {
            path: change.path.clone(),
            value: change.after.clone(),
        })
        .collect();
    let next = document::apply(raw, baseline.format, &field_changes)?;
    let next_value = document::parse(&next, baseline.format)?.value;
    for binding in &approved_auto {
        let reference = parse_router_ref(&binding.router).ok_or(Code::OpencodeUnsupported)?;
        if !router_ref_declared(&next_value, &reference) {
            return Err(Code::OpencodeConflict);
        }
    }
    let warnings = {
        let mut warnings = projection(baseline, None)?.warnings;
        if route.is_some() {
            warnings.push(
                "Router 片段来自当前 Core 快照；文件保存不证明 Core 在线或 OpenCode 已重载".into(),
            );
        }
        warnings
    };
    let mut lines = preview_lines(&changes);
    for binding in &approved_auto {
        lines.push(format!(
            "+ 自动：Agent {} 使用 Router {}；Router 额度用完后把该 Agent 的 model 切到 OpenCode 订阅 {}（只改这一个字段；OpenCode 是否即时重载未验证）",
            binding.agent_id, binding.router, binding.fallback
        ));
    }
    lines.extend(limit_lines);
    let plan = Plan {
        id: plan_id.clone(),
        baseline_id: baseline.id.clone(),
        target: baseline.target.clone(),
        directory: baseline.directory,
        missing_parent: baseline.missing_parent,
        original: baseline.raw.clone(),
        original_stamp: baseline.stamp.clone(),
        next,
        fields: changes.clone(),
        auto: approved_auto,
        owned_plugin: None,
        settings: baseline.settings.clone(),
        route: route.cloned(),
        check: Some(PlanCheck {
            version: edit_provider_version(&baseline.value, sync_router),
            ownership,
            sync_router: sync_router || !written_ids.is_empty(),
            router_ids: written_ids.clone(),
        }),
        sibling,
    };
    Ok((
        plan,
        ConfigPreview {
            target: baseline.target.clone(),
            baseline_id: baseline.id.clone(),
            draft_revision,
            plan_id,
            lines,
            warnings,
        },
    ))
}

fn split_model_variant(value: &str) -> (Option<&str>, Option<&str>) {
    match value.rsplit_once('#') {
        Some((model, variant)) => (Some(model), Some(variant)),
        None => (Some(value), None),
    }
}

fn limit_text(value: u64) -> String {
    if value.is_multiple_of(1000) {
        format!("{}k", value / 1000)
    } else {
        value.to_string()
    }
}

fn build_undo_plan(
    baseline: &Baseline,
    plan_id: String,
    draft_revision: String,
    record: &UndoRecord,
) -> Result<(Plan, ConfigPreview), Code> {
    let sibling = sibling_guard(&baseline.target)?;
    let undo = undo::plan_undo(
        record,
        baseline.raw.as_deref().unwrap_or(NEW_FILE),
        baseline.format,
        baseline.legacy_token.as_deref(),
    )?;
    let mut lines = undo_lines(&undo.fields);
    if undo.owned_plugin.is_some() {
        lines.push("- managed 插件入口：撤销本次写入（其他插件与注释保留）".into());
    }
    let warnings = projection(baseline, None)?.warnings;
    let plan = Plan {
        id: plan_id.clone(),
        baseline_id: baseline.id.clone(),
        target: baseline.target.clone(),
        directory: baseline.directory,
        missing_parent: baseline.missing_parent,
        original: baseline.raw.clone(),
        original_stamp: baseline.stamp.clone(),
        next: undo.next,
        fields: undo.fields,
        auto: Vec::new(),
        owned_plugin: undo.owned_plugin,
        settings: baseline.settings.clone(),
        route: None,
        check: None,
        sibling,
    };
    Ok((
        plan,
        ConfigPreview {
            target: baseline.target.clone(),
            baseline_id: baseline.id.clone(),
            draft_revision,
            plan_id,
            lines,
            warnings,
        },
    ))
}

#[cfg(test)]
pub(super) fn undo_via_editor(
    store: &SettingsStore,
    target: &Target,
    undo_id: &str,
) -> Result<(Vec<u8>, Vec<String>), Code> {
    let baseline = read_baseline(store, target.clone(), "test-baseline".into())?;
    undo::reconcile(
        store,
        &baseline.target.path,
        &baseline.directory,
        baseline.raw.as_deref(),
        baseline.stamp.as_ref(),
    )?;
    let record = undo::load_completed(store, &baseline.target.path, &baseline.directory, undo_id)?;
    let (plan, preview) = build_undo_plan(&baseline, "test-plan".into(), "draft".into(), &record)?;
    publish_plan(store, &plan)?;
    Ok((plan.next, preview.lines))
}

// The nested OpenCode limit is compared field by field, including the
// optional input limit, so an absent value never matches a declared one.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
struct RouteLimit {
    context: u64,
    input: Option<u64>,
    output: u64,
}

fn limit_value(value: Option<&Value>, error: Code) -> Result<u64, Code> {
    value
        .and_then(Value::as_u64)
        .filter(|value| (1..=MAX_SAFE_LIMIT).contains(value))
        .ok_or(error)
}

fn parse_limit(limit: &Map<String, Value>, error: Code) -> Result<RouteLimit, Code> {
    let context = limit_value(limit.get("context"), error)?;
    let input = match limit.get("input") {
        Some(value) => Some(limit_value(Some(value), error)?),
        None => None,
    };
    if input.is_some_and(|input| input > context) {
        return Err(error);
    }
    let output = limit_value(limit.get("output"), error)?;
    Ok(RouteLimit {
        context,
        input,
        output,
    })
}

fn model_limit(model: &Value, error: Code) -> Result<RouteLimit, Code> {
    let limit = model.get("limit").and_then(Value::as_object).ok_or(error)?;
    parse_limit(limit, error)
}

fn route_limits(provider: &Value) -> Result<BTreeMap<String, RouteLimit>, Code> {
    let models = provider
        .get("models")
        .and_then(Value::as_object)
        .ok_or(Code::OpencodeUnsupported)?;
    let mut limits = BTreeMap::new();
    for (route, model) in models {
        if !crate::control::slug(route) {
            return Err(Code::OpencodeUnsupported);
        }
        limits.insert(
            route.clone(),
            model_limit(model, Code::OpencodeUnsupported)?,
        );
    }
    Ok(limits)
}

fn endpoint_limit(endpoint: &Map<String, Value>) -> Result<RouteLimit, Code> {
    if let Some(open_code) = endpoint.get("open_code_limit") {
        return parse_limit(
            open_code.as_object().ok_or(Code::ConfigInvalid)?,
            Code::ConfigInvalid,
        );
    }
    // Older endpoints have no OpenCode-specific input limit to attest.
    Ok(RouteLimit {
        context: limit_value(endpoint.get("context_limit"), Code::ConfigInvalid)?,
        input: None,
        output: limit_value(endpoint.get("output_limit"), Code::ConfigInvalid)?,
    })
}

fn endpoint_limits(snapshot: &Value) -> Result<BTreeMap<String, RouteLimit>, Code> {
    let endpoints = snapshot
        .get("endpoints")
        .and_then(Value::as_array)
        .ok_or(Code::ConfigInvalid)?;
    let mut limits = BTreeMap::new();
    for endpoint in endpoints {
        let endpoint = endpoint.as_object().ok_or(Code::ConfigInvalid)?;
        let id = endpoint
            .get("id")
            .and_then(Value::as_str)
            .ok_or(Code::ConfigInvalid)?;
        if !crate::control::slug(id) {
            return Err(Code::ConfigInvalid);
        }
        if limits
            .insert(id.to_owned(), endpoint_limit(endpoint)?)
            .is_some()
        {
            return Err(Code::ConfigInvalid);
        }
    }
    Ok(limits)
}

pub(super) fn candidate_capabilities(
    provider: &Value,
    version: Version,
) -> Result<BTreeMap<String, RouteCapabilities>, Code> {
    let models = provider
        .get("models")
        .and_then(Value::as_object)
        .ok_or(Code::OpencodeUnsupported)?;
    let mut capabilities = BTreeMap::new();
    for (route, model) in models {
        if !crate::control::slug(route) {
            return Err(Code::OpencodeUnsupported);
        }
        let model = model.as_object().ok_or(Code::OpencodeUnsupported)?;
        capabilities.insert(
            route.clone(),
            model_capabilities(model, version, Code::OpencodeUnsupported)?,
        );
    }
    Ok(capabilities)
}

// The live view is produced from the same published routing document as the
// candidate. A missing or non-boolean capability is not verifiable, so it is
// refused instead of guessed from the unchanged generation or numeric limits.
pub(super) fn live_capabilities(
    snapshot: &Value,
) -> Result<BTreeMap<String, RouteCapabilities>, Code> {
    let endpoints = snapshot
        .get("endpoints")
        .and_then(Value::as_array)
        .ok_or(Code::ConfigInvalid)?;
    let mut capabilities = BTreeMap::new();
    for endpoint in endpoints {
        let endpoint = endpoint.as_object().ok_or(Code::ConfigInvalid)?;
        let id = endpoint
            .get("id")
            .and_then(Value::as_str)
            .ok_or(Code::ConfigInvalid)?;
        if !crate::control::slug(id) {
            return Err(Code::ConfigInvalid);
        }
        let live = endpoint
            .get("capabilities")
            .and_then(Value::as_object)
            .ok_or(Code::ConfigInvalid)?;
        let projected = RouteCapabilities {
            tools: live
                .get("tools")
                .and_then(Value::as_bool)
                .ok_or(Code::ConfigInvalid)?,
            images: live
                .get("images")
                .and_then(Value::as_bool)
                .ok_or(Code::ConfigInvalid)?,
            reasoning: live
                .get("reasoning")
                .and_then(Value::as_bool)
                .ok_or(Code::ConfigInvalid)?,
        };
        if capabilities.insert(id.to_owned(), projected).is_some() {
            return Err(Code::ConfigInvalid);
        }
    }
    Ok(capabilities)
}

pub(super) fn check_capabilities(
    provider: &Value,
    version: Version,
    snapshot: &Value,
) -> Result<(), Code> {
    let candidate = candidate_capabilities(provider, version)?;
    let live = live_capabilities(snapshot)?;
    // The snapshot also carries decision-only endpoints that are not
    // conversation models. Only the candidate's visible IDs are compared; an
    // extra snapshot endpoint is not a missing generated model.
    for (id, candidate) in &candidate {
        let live = live.get(id).ok_or(Code::ConfigInvalid)?;
        if candidate.tools != live.tools
            || candidate.images != live.images
            || candidate.reasoning != live.reasoning
        {
            return Err(Code::ConfigInvalid);
        }
    }
    Ok(())
}

pub(super) fn check_limits(provider: &Value, snapshot: &Value) -> Result<(), Code> {
    let candidate = route_limits(provider)?;
    let live = endpoint_limits(snapshot)?;
    for (id, candidate) in &candidate {
        let live = live.get(id).ok_or(Code::ConfigInvalid)?;
        if candidate != live {
            return Err(Code::ConfigInvalid);
        }
    }
    Ok(())
}

// The integration command compiles the on-disk candidate offline. Stable
// before/after snapshots alone do not prove that the candidate's route
// declarations are the ones the authenticated live Core actually serves.
fn validate_route_endpoints(provider: &Value, snapshot: &Value) -> Result<(), Code> {
    check_limits(provider, snapshot)?;
    check_capabilities(provider, Version::V2, snapshot)
}

fn parse_route_provider(
    fragment: &str,
    paths: &CorePaths,
    snapshot: &Value,
) -> Result<Value, Code> {
    let value = document::parse(fragment.as_bytes(), Format::Json)?.value;
    let provider = value
        .get("providers")
        .and_then(|providers| providers.get(ROUTER_PROVIDER))
        .cloned()
        .ok_or(Code::ConfigInvalid)?;
    let settings = provider
        .get("settings")
        .and_then(Value::as_object)
        .ok_or(Code::ConfigInvalid)?;
    let addr = snapshot
        .get("settings")
        .and_then(|settings| settings.get("data_addr"))
        .and_then(Value::as_str)
        .ok_or(Code::ConfigInvalid)?;
    if settings.get("baseURL").and_then(Value::as_str) != Some(&format!("http://{addr}/v1"))
        || settings.get("apiKey").and_then(Value::as_str)
            != Some(&format!("{{file:{}/data-token}}", paths.state.display()))
    {
        return Err(Code::ConfigInvalid);
    }
    let headers = provider
        .get("headers")
        .and_then(Value::as_object)
        .ok_or(Code::ConfigInvalid)?;
    let markers = marker_count(headers);
    if markers.len() != 1
        || headers.get(&markers[0]).and_then(Value::as_str) != Some("opencode")
        || !provider
            .get("package")
            .and_then(Value::as_str)
            .is_some_and(recognized_package)
    {
        return Err(Code::ConfigInvalid);
    }
    route_routes(&provider)?;
    validate_route_endpoints(&provider, snapshot)?;
    Ok(provider)
}

async fn load_route(
    app: &tauri::AppHandle,
    store: &SettingsStore,
    baseline: &Baseline,
) -> Result<RouteBinding, Code> {
    if store.get()? != baseline.settings {
        return Err(Code::OpencodeConflict);
    }
    let paths = store.core_paths()?;
    let before = services::json(&paths, "/api/v3/snapshot").await?;
    if before["settings"]["config_path"].as_str() != paths.config.to_str() {
        return Err(Code::OpencodeConflict);
    }
    let fragment = app
        .state::<Arc<CoreManager>>()
        .integrate_reserved(store, Version::V2)
        .map_err(|error| error.code)?;
    parse_route_provider(&fragment, &paths, &before)?;
    let after = services::json(&paths, "/api/v3/snapshot").await?;
    if generation(&before) != generation(&after)
        || after["settings"]["config_path"].as_str() != paths.config.to_str()
    {
        return Err(Code::OpencodeConflict);
    }
    // Same fragment, same parser, checked again against the post-await live
    // snapshot before the binding can be used by preview or write.
    let provider = parse_route_provider(&fragment, &paths, &after)?;
    Ok(RouteBinding {
        paths,
        settings: baseline.settings.clone(),
        generation: generation(&after),
        routes: route_routes(&provider)?,
        provider,
    })
}

fn check_route(binding: &RouteBinding, fresh: &RouteBinding) -> Result<(), Code> {
    if binding.paths != fresh.paths
        || binding.settings != fresh.settings
        || binding.generation != fresh.generation
        || binding.provider != fresh.provider
        || binding.routes != fresh.routes
    {
        return Err(Code::OpencodeConflict);
    }
    Ok(())
}

#[cfg(test)]
thread_local! {
    static BEFORE_PUBLISH: std::cell::RefCell<Option<Box<dyn FnOnce()>>> =
        const { std::cell::RefCell::new(None) };
    static AFTER_PUBLISH: std::cell::RefCell<Option<Vec<u8>>> =
        const { std::cell::RefCell::new(None) };
}

#[cfg(test)]
fn arm_before_publish(hook: Box<dyn FnOnce()>) {
    BEFORE_PUBLISH.with(|slot| *slot.borrow_mut() = Some(hook));
}

#[cfg(test)]
fn arm_after_publish_mutation(bytes: Vec<u8>) {
    AFTER_PUBLISH.with(|slot| *slot.borrow_mut() = Some(bytes));
}

#[cfg(test)]
fn run_before_publish() {
    if let Some(hook) = BEFORE_PUBLISH.with(|slot| slot.borrow_mut().take()) {
        hook();
    }
}

#[cfg(not(test))]
fn run_before_publish() {}

#[cfg(test)]
fn run_after_publish_mutation(path: &Path) -> Result<(), Code> {
    let Some(bytes) = AFTER_PUBLISH.with(|slot| slot.borrow_mut().take()) else {
        return Ok(());
    };
    std::fs::write(path, bytes).map_err(|_| Code::OpencodeRecoveryRequired)?;
    std::fs::File::open(path)
        .and_then(|file| file.sync_all())
        .map_err(|_| Code::OpencodeRecoveryRequired)
}

#[cfg(not(test))]
fn run_after_publish_mutation(_path: &Path) -> Result<(), Code> {
    Ok(())
}

fn unique_temp(prefix: &str) -> Result<String, Code> {
    Ok(format!(
        ".{prefix}-{}-{}.tmp",
        std::process::id(),
        SystemTime::now()
            .duration_since(UNIX_EPOCH)
            .map_err(|_| Code::Io)?
            .as_nanos()
    ))
}

fn publish_plan(store: &SettingsStore, plan: &Plan) -> Result<String, Code> {
    publish_plan_tracked(store, plan, None)
}

fn publish_plan_tracked(
    store: &SettingsStore,
    plan: &Plan,
    mut publication_attempted: Option<&mut bool>,
) -> Result<String, Code> {
    let name = json_name(&plan.target.path)?.to_owned();
    let mut directory = Directory::open(
        plan.target
            .path
            .parent()
            .ok_or(Code::OpencodeRecoveryRequired)?,
    )?;
    if directory.missing.is_empty() == plan.missing_parent
        || directory_identity(&directory)? != plan.directory
        || (plan.missing_parent && (!plan.target.is_default || plan.original.is_some()))
    {
        return Err(Code::OpencodeConflict);
    }
    directory.validate()?;
    reject_acl(&directory.file)?;
    let current = if plan.missing_parent {
        None
    } else {
        checked_read(&directory, &name)?
    };
    if current.as_ref().map(|(raw, _)| raw) != plan.original.as_ref()
        || current.as_ref().map(|(_, stamp)| stamp) != plan.original_stamp.as_ref()
    {
        return Err(Code::OpencodeConflict);
    }
    // The preview's evidence is revalidated against the unchanged file before
    // the backup or journal is created. Ownership, routing policy and the
    // default JSONC override must all still hold.
    if let Some(check) = &plan.check {
        if check.sync_router {
            let format = config_format(&plan.target.path)?;
            let value = match &plan.original {
                Some(raw) => document::parse(raw, format)?.value,
                None => json!({}),
            };
            for id in &check.router_ids {
                check_router_policy(&value, id)?;
            }
            if new_entry_ownership(
                store,
                &plan.target.path,
                &plan.directory,
                &value,
                check.version,
            )? != check.ownership
            {
                return Err(Code::OpencodeConflict);
            }
        }
    }
    if let Some(guard) = &plan.sibling {
        verify_sibling_guard(&plan.target.path, guard)?;
    } else if sibling_guard(&plan.target)?.is_some() {
        return Err(Code::OpencodeConflict);
    }
    let journal = undo::Journal::bind(store, true)?.ok_or(Code::OpencodeRecoveryRequired)?;
    let mut sibling = plan.sibling.clone();
    if plan.missing_parent {
        directory = directory.create()?;
        directory.validate()?;
        reject_acl(&directory.file)?;
        if let Some(guard) = &mut sibling {
            if !guard.missing_parent || guard.snapshot.is_some() {
                return Err(Code::OpencodeConflict);
            }
            guard.directory = directory_identity(&directory)?;
            guard.missing_parent = false;
        }
    }
    let identity = directory_identity(&directory)?;

    if let Some(original) = &plan.original {
        let backup = format!(
            "{name}.modelrouter-{}-{:09}.bak",
            SystemTime::now()
                .duration_since(UNIX_EPOCH)
                .map_err(|_| Code::OpencodeRecoveryRequired)?
                .as_secs(),
            SystemTime::now()
                .duration_since(UNIX_EPOCH)
                .map_err(|_| Code::OpencodeRecoveryRequired)?
                .subsec_nanos()
        );
        let mut file = open_at(
            &directory.file,
            backup.as_ref(),
            libc::O_WRONLY | libc::O_CREAT | libc::O_EXCL,
            0o600,
        )
        .map_err(|_| Code::OpencodeRecoveryRequired)?;
        file.set_permissions(std::fs::Permissions::from_mode(0o600))
            .map_err(|_| Code::OpencodeRecoveryRequired)?;
        reject_acl(&file)?;
        file.write_all(original)
            .map_err(|_| Code::OpencodeRecoveryRequired)?;
        file.sync_all()
            .map_err(|_| Code::OpencodeRecoveryRequired)?;
        verify_backup(&directory, &backup, original).map_err(|_| Code::OpencodeRecoveryRequired)?;
        directory
            .file
            .sync_all()
            .map_err(|_| Code::OpencodeRecoveryRequired)?;
    }

    let record = UndoRecord {
        version: 1,
        id: String::new(),
        state: JournalState::Prepared,
        target_path: plan.target.path.clone(),
        directory_identity: identity,
        original_stamp: plan
            .original_stamp
            .as_ref()
            .map(undo::StoredStamp::from_stamp)
            .transpose()?,
        last_published_stamp: None,
        original_bytes: plan.original.clone(),
        next_bytes: plan.next.clone(),
        fields: plan.fields.clone(),
        owned_plugin: plan.owned_plugin.clone(),
    };
    let temp = unique_temp("opencode-config")?;
    let journal = journal.prepare(&record)?;
    run_before_publish();

    let mut temp_created = false;
    let mut attempted = false;
    let result = (|| {
        let mut file = open_at(
            &directory.file,
            temp.as_ref(),
            libc::O_WRONLY | libc::O_CREAT | libc::O_EXCL,
            0o600,
        )
        .map_err(|_| Code::OpencodeRecoveryRequired)?;
        temp_created = true;
        let mode = plan
            .original_stamp
            .as_ref()
            .map_or(0o600, |stamp| stamp.mode & 0o777);
        file.set_permissions(std::fs::Permissions::from_mode(mode))
            .map_err(|_| Code::OpencodeRecoveryRequired)?;
        reject_acl(&file)?;
        file.write_all(&plan.next)
            .map_err(|_| Code::OpencodeRecoveryRequired)?;
        file.sync_all()
            .map_err(|_| Code::OpencodeRecoveryRequired)?;
        directory.validate()?;
        if directory_identity(&directory)? != identity {
            return Err(Code::OpencodeConflict);
        }
        let final_read = checked_read(&directory, &name)?;
        if final_read.as_ref().map(|(raw, _)| raw) != plan.original.as_ref()
            || final_read.as_ref().map(|(_, stamp)| stamp) != plan.original_stamp.as_ref()
        {
            return Err(Code::OpencodeConflict);
        }
        if let Some(guard) = &sibling {
            verify_sibling_guard(&plan.target.path, guard)?;
        }
        journal.verify_reachable(store)?;
        attempted = true;
        publish(&directory, &temp, &name, plan.original.is_none())
            .map_err(|_| Code::OpencodeRecoveryRequired)?;
        directory
            .file
            .sync_all()
            .map_err(|_| Code::OpencodeRecoveryRequired)?;
        run_after_publish_mutation(&plan.target.path)?;
        let (readback, stamp) = checked_read(&directory, &name)
            .map_err(|_| Code::OpencodeRecoveryRequired)?
            .ok_or(Code::OpencodeRecoveryRequired)?;
        if readback != plan.next
            || stamp.mode & 0o777 != mode
            || (plan
                .original_stamp
                .as_ref()
                .is_some_and(|old| old.ino == stamp.ino))
        {
            return Err(Code::OpencodeRecoveryRequired);
        }
        journal.complete(&stamp)?;
        Ok(stamp)
    })();
    if temp_created {
        if let Ok(temp) = super::cname(temp.as_ref()) {
            unsafe {
                libc::unlinkat(directory.file.as_raw_fd(), temp.as_ptr(), 0);
            }
        }
    }
    if let Some(publication_attempted) = publication_attempted.take() {
        *publication_attempted = attempted;
        if result.is_err() && !attempted {
            journal.verify_reachable(store)?;
            journal.abandon_unpublished()?;
        }
    }
    result.map(|_| journal.id().to_owned())
}

// The Applications provider flow shares the editor's backup, private journal,
// atomic publication, drift checks and field-wise undo. Its preview already
// resolved ownership, the opposite provider map and the default JSONC override;
// publication revalidates those decisions against the unchanged file.
#[derive(Clone, Debug)]
pub(super) struct ProviderPlan {
    pub(super) target: Target,
    pub(super) original: Option<(Vec<u8>, Stamp)>,
    pub(super) directory: DirectoryIdentity,
    pub(super) missing_parent: bool,
    pub(super) next: Vec<u8>,
    pub(super) fields: Vec<UndoField>,
    pub(super) provider: Value,
    pub(super) version: Version,
    pub(super) ownership: EntryOwnership,
    pub(super) sibling: Option<SiblingGuard>,
}

pub(super) fn publish_provider(store: &SettingsStore, plan: ProviderPlan) -> Result<String, Code> {
    // Recompute the approved merge from the unchanged original so a commit
    // rechecks the provider map, the opposite-map shadow and the routing policy.
    let format = config_format(&plan.target.path)?;
    let current = match &plan.original {
        Some((raw, _)) => document::parse(raw, format)?.value,
        None => json!({}),
    };
    let mut merged = merge_provider(&current, &plan.provider, plan.version, plan.ownership)?;
    if plan.original.is_none() {
        merged.insert(
            0,
            UndoField {
                path: vec!["$schema".into()],
                before: None,
                after: Some(Value::String(SCHEMA_URL.into())),
            },
        );
    }
    if merged != plan.fields {
        return Err(Code::OpencodeConflict);
    }
    let mut router_ids: Vec<&'static str> = plan
        .fields
        .iter()
        .filter_map(|field| match (field.path.first(), field.path.get(1)) {
            (Some(map), Some(id)) if map == "providers" || map == "provider" => ROUTER_PROVIDERS
                .iter()
                .copied()
                .find(|candidate| id == candidate),
            _ => None,
        })
        .collect();
    if router_ids.is_empty() {
        router_ids.push(ROUTER_PROVIDER);
    }
    router_ids.dedup();
    let plan = Plan {
        id: String::new(),
        baseline_id: String::new(),
        target: plan.target,
        directory: plan.directory,
        missing_parent: plan.missing_parent,
        original_stamp: plan.original.as_ref().map(|(_, stamp)| stamp.clone()),
        original: plan.original.map(|(raw, _)| raw),
        next: plan.next,
        fields: plan.fields,
        auto: Vec::new(),
        owned_plugin: None,
        settings: store.get()?,
        route: None,
        check: Some(PlanCheck {
            version: plan.version,
            ownership: plan.ownership,
            sync_router: true,
            router_ids,
        }),
        sibling: plan.sibling,
    };
    publish_plan(store, &plan)
}

// The managed entry uses the same backup, private journal, atomic publication,
// drift checks and field-wise undo as the existing JSONC editor. It only
// supplies the already-approved next bytes, the exact changed leaves and the
// optional plugin-array entry this write owns.
#[allow(clippy::too_many_arguments)]
pub(super) fn publish_managed(
    store: &SettingsStore,
    target: &Target,
    original: Option<(Vec<u8>, Stamp)>,
    directory: DirectoryIdentity,
    next: Vec<u8>,
    fields: Vec<UndoField>,
    owned_plugin: Option<undo::OwnedPluginChange>,
    sibling: Option<SiblingGuard>,
) -> Result<String, Code> {
    let plan = Plan {
        id: String::new(),
        baseline_id: String::new(),
        target: target.clone(),
        directory,
        missing_parent: false,
        original_stamp: original.as_ref().map(|(_, stamp)| stamp.clone()),
        original: original.map(|(raw, _)| raw),
        next,
        fields,
        auto: Vec::new(),
        owned_plugin,
        settings: store.get()?,
        route: None,
        check: None,
        // Managed writes land on whatever target the caller selected, including
        // the default JSON/JSONC pair, so they carry the preview-time guard.
        sibling,
    };
    publish_plan(store, &plan)
}

fn stale() -> Code {
    Code::OpencodeConflict
}

pub(super) fn routes_from_fragment(fragment: &str) -> Option<BTreeSet<String>> {
    let value: Value = serde_json::from_str(fragment).ok()?;
    let provider = value.get("providers").or_else(|| value.get("provider"))?;
    let models = provider.get(ROUTER_PROVIDER)?.get("models")?.as_object()?;
    let mut routes = BTreeSet::new();
    for id in models.keys() {
        if !crate::control::slug(id) || !routes.insert(id.clone()) {
            return None;
        }
    }
    Some(routes)
}

async fn load_core_routes(
    app: &tauri::AppHandle,
    store: &SettingsStore,
) -> Option<BTreeSet<String>> {
    let fragment = app
        .state::<Arc<CoreManager>>()
        .integrate_reserved(store, Version::V2)
        .ok()?;
    routes_from_fragment(&fragment)
}

#[tauri::command]
pub async fn opencode_config_read(
    app: tauri::AppHandle,
    generation: String,
) -> Result<ConfigProjection, Code> {
    let store = app.state::<Arc<SettingsStore>>();
    let _operation = store.reserve()?;
    let plans = app.state::<Plans>();
    let mut baseline = {
        let mut plans = plans.0.lock().map_err(|_| Code::Io)?;
        let target = plans.target_for_editor(&store)?;
        if !plans.read_allowed() {
            return Err(Code::ConfigInvalid);
        }
        if target.missing {
            return Err(Code::OpencodeTargetMissing);
        }
        if validate_numeric(&generation)? != validate_numeric(&target.generation)? {
            return Err(stale());
        }
        plans.editor.invalidate();
        let id = plans.editor.next_id()?;
        read_selected_baseline(&store, &mut plans, target, id)?
    };
    baseline.core_routes = load_core_routes(&app, &store).await;
    let undo_id = undo::reconcile(
        &store,
        &baseline.target.path,
        &baseline.directory,
        baseline.raw.as_deref(),
        baseline.stamp.as_ref(),
    )?;
    let projection = projection(&baseline, undo_id)?;
    let mut plans = plans.0.lock().map_err(|_| Code::Io)?;
    if plans.editor.baseline.is_some() {
        return Err(stale());
    }
    plans.editor.baseline = Some(baseline);
    Ok(projection)
}

fn peek_route_protocols(
    store: &SettingsStore,
    plans: &Plans,
) -> Result<Vec<RouteProtocolProjection>, Code> {
    let target = || {
        plans
            .0
            .lock()
            .map_err(|_| Code::Io)?
            .target_for_route_protocols(store)
    };
    let (generation, path) = target()?;
    let format = config_format(&path)?;
    let (raw, _) = super::read(&path)?.ok_or(Code::OpencodeTargetMissing)?;
    let value = document::parse(&raw, format)?.value;
    let protocols = route_protocols(&value)
        .into_iter()
        .take(MAX_FIELDS)
        .collect();
    // Discard a result if selection changed while reading outside the plans lock.
    if target()? != (generation, path) {
        return Err(stale());
    }
    Ok(protocols)
}

#[tauri::command]
pub async fn opencode_config_peek(
    app: tauri::AppHandle,
) -> Result<Vec<RouteProtocolProjection>, Code> {
    tauri::async_runtime::spawn_blocking(move || {
        peek_route_protocols(&app.state::<Arc<SettingsStore>>(), &app.state::<Plans>())
    })
    .await
    .map_err(|_| Code::Io)?
}

#[tauri::command]
pub async fn opencode_config_preview(
    app: tauri::AppHandle,
    request: ConfigPreviewRequest,
) -> Result<ConfigPreview, Code> {
    validate_draft_revision(&request.draft_revision)?;
    let store = app.state::<Arc<SettingsStore>>();
    let _operation = store.reserve()?;
    let plans = app.state::<Plans>();
    let (target, baseline, plan_id) = {
        let mut plans = plans.0.lock().map_err(|_| Code::Io)?;
        let target = plans.target_for_editor(&store)?;
        if target.missing {
            return Err(Code::OpencodeTargetMissing);
        }
        if validate_numeric(&request.generation)? != validate_numeric(&target.generation)? {
            return Err(stale());
        }
        let baseline = plans.editor.baseline.clone().ok_or_else(stale)?;
        if baseline.id != request.baseline_id
            || baseline.target.path != target.path
            || baseline.target.generation != target.generation
        {
            return Err(stale());
        }
        // A new preview attempt invalidates the old one even if the new preview
        // later fails before producing a ticket.
        plans.editor.plan = None;
        let id = plans.editor.next_id()?;
        (target, baseline, id)
    };
    let current = read_target(&target.path)?;
    if !same_current(&baseline, &current) {
        return Err(stale());
    }
    if store.get()? != baseline.settings {
        return Err(stale());
    }
    let (plan, preview) = match &request.intent {
        EditIntent::Undo { undo_id } => {
            let record = undo::load_completed(&store, &target.path, &baseline.directory, undo_id)?;
            build_undo_plan(&baseline, plan_id, request.draft_revision.clone(), &record)?
        }
        EditIntent::Edit {
            edits,
            sync_router,
            auto,
            protocols,
        } => {
            let route = if route_needed(&baseline, edits, *sync_router)? {
                Some(load_route(&app, &store, &baseline).await?)
            } else {
                None
            };
            let version = edit_provider_version(&baseline.value, *sync_router);
            let ownership = entry_ownership(&store, &baseline, version)?;
            build_edit_plan_ext(
                &baseline,
                plan_id,
                request.draft_revision.clone(),
                edits,
                *sync_router,
                route.as_ref(),
                ownership,
                auto,
                protocols,
            )?
        }
    };
    let mut plans = plans.0.lock().map_err(|_| Code::Io)?;
    if plans.editor.baseline.as_ref().map(|value| &value.id) != Some(&baseline.id) {
        return Err(stale());
    }
    plans.editor.plan = Some(plan);
    Ok(preview)
}

fn publish_config_edit(
    store: &SettingsStore,
    plans: &mut super::PlanState,
    plan: &Plan,
) -> Result<Option<String>, Code> {
    let current = read_target(&plan.target.path)?;
    if plan.original != current.raw
        || plan.original_stamp != current.stamp
        || plan.directory != current.directory
        || plan.missing_parent != current.missing_parent
    {
        return Err(stale());
    }
    plans.observe_selected_file(current.raw.is_some())?;
    let no_op = plan.fields.is_empty();
    if no_op && plan.next != plan.original.as_deref().unwrap_or_default() {
        return Err(Code::ConfigInvalid);
    }
    let auto = !plan.auto.is_empty();
    if auto {
        super::quota::prepare_auto_bindings(store, &plan.target.path, &plan.auto)?;
    }
    let mut attempted = false;
    let result = (|| {
        let id = if no_op {
            // A settings-only opt-in does not create a backup or undo entry.
            None
        } else {
            Some(plans.publish_selected(|| {
                if auto {
                    publish_plan_tracked(store, plan, Some(&mut attempted))
                } else {
                    publish_plan(store, plan)
                }
            })?)
        };
        if auto {
            super::quota::apply_auto_bindings(store, &plan.target.path, &plan.auto)?;
        }
        Ok(id)
    })();
    if result.is_err() {
        plans.editor.invalidate();
        if auto && !attempted {
            super::quota::discard_auto_bindings(store, &plan.target.path, &plan.auto)?;
        }
    }
    result
}

#[tauri::command]
pub async fn opencode_config_write(
    app: tauri::AppHandle,
    request: ConfigWriteRequest,
) -> Result<ConfigWriteResult, Code> {
    let store = app.state::<Arc<SettingsStore>>();
    let _operation = store.reserve()?;
    let plans = app.state::<Plans>();
    let (plan, baseline) = {
        let mut plans = plans.0.lock().map_err(|_| Code::Io)?;
        let target = plans.target_for_editor(&store)?;
        if target.missing {
            return Err(Code::OpencodeTargetMissing);
        }
        if validate_numeric(&request.generation)? != validate_numeric(&target.generation)? {
            return Err(stale());
        }
        let plan = plans.editor.plan.take().ok_or_else(stale)?;
        if plan.id != request.plan_id
            || plan.target.path != target.path
            || plan.target.generation != target.generation
        {
            return Err(stale());
        }
        let baseline = plans.editor.baseline.clone().ok_or_else(stale)?;
        if baseline.id != plan.baseline_id {
            return Err(stale());
        }
        (plan, baseline)
    };
    if plan.settings != store.get()? {
        return Err(stale());
    }
    if let Some(binding) = &plan.route {
        if store.core_paths()? != binding.paths {
            return Err(stale());
        }
        let fresh = load_route(&app, &store, &baseline).await?;
        check_route(binding, &fresh)?;
    }
    let (undo_id, baseline) = {
        let mut plans = plans.0.lock().map_err(|_| Code::Io)?;
        let id = publish_config_edit(&store, &mut plans, &plan)?;
        plans.editor.plan = None;
        let new_id = plans.editor.next_id()?;
        let baseline = read_selected_baseline(&store, &mut plans, plan.target.clone(), new_id);
        (id, baseline)
    };
    let baseline = match baseline {
        Ok(mut baseline) => {
            baseline.core_routes = load_core_routes(&app, &store).await;
            baseline
        }
        Err(_) => {
            plans.0.lock().map_err(|_| Code::Io)?.editor.invalidate();
            return Err(Code::OpencodeRecoveryRequired);
        }
    };
    let undo_id = match undo_id {
        Some(id) => Some(id),
        None => undo::reconcile(
            &store,
            &baseline.target.path,
            &baseline.directory,
            baseline.raw.as_deref(),
            baseline.stamp.as_ref(),
        )?,
    };
    let saved_projection = match projection(&baseline, undo_id) {
        Ok(projection) => projection,
        Err(error) => {
            if let Ok(mut plans) = plans.0.lock() {
                plans.editor.invalidate();
            }
            return Err(error);
        }
    };
    let mut plans = plans.0.lock().map_err(|_| Code::Io)?;
    plans.editor.baseline = Some(baseline);
    Ok(ConfigWriteResult {
        projection: saved_projection,
        status: WriteStatus::Saved,
    })
}

// --- Automatic Router -> subscription fallback -------------------------------
// The automatic path never accepts a caller-supplied target, model or arbitrary
// field. It reads the selected file, checks that this Agent's exact current
// Router reference matches the stored binding, and writes only that Agent's
// `model` (or, for V1, the model member while leaving the variant untouched).

#[derive(Clone, Debug, PartialEq, Eq)]
pub(super) struct QuotaAgentFile {
    pub(super) agent_id: String,
    pub(super) current: Option<String>,
}

// Automatic switching is allowed only while this Agent still points at a
// Router provider entry that targets the same verified Core and data-token
// file. A changed baseURL/key/route/variant is a redirect, not a fallback.
pub(super) struct QuotaRouterTarget<'a> {
    pub(super) model: &'a str,
    pub(super) data_addr: &'a str,
    pub(super) state_dir: &'a Path,
}

fn quota_verify_router_target(
    value: &Value,
    agent_id: &str,
    proof: &QuotaRouterTarget<'_>,
) -> Result<(), Code> {
    let QuotaRouterTarget {
        model: router,
        data_addr,
        state_dir,
    } = *proof;
    let reference = parse_router_ref(router).ok_or(Code::OpencodeUnsupported)?;
    if !ROUTER_PROVIDERS.contains(&reference.provider) {
        return Err(Code::OpencodeUnsupported);
    }
    let Some((agent, source)) = agent_source(value, agent_id) else {
        return Err(Code::OpencodeUnsupported);
    };
    let Some(agent) = agent.as_object() else {
        return Err(Code::OpencodeUnsupported);
    };
    let (current, editable, _) = legacy_agent_model(agent, source);
    if !editable || current.as_deref() != Some(router) {
        return Err(Code::OpencodeConflict);
    }
    let Some((entry, version)) = router_entry(value, reference.provider) else {
        return Err(Code::OpencodeConflict);
    };
    if !router_ref_declared(value, &reference) {
        return Err(Code::OpencodeConflict);
    }
    let options = entry
        .get(version.options())
        .and_then(Value::as_object)
        .ok_or(Code::OpencodeConflict)?;
    let expected_base = format!("http://{data_addr}/v1");
    let expected_key = format!("{{file:{}/data-token}}", state_dir.display());
    if options.get("baseURL").and_then(Value::as_str) != Some(expected_base.as_str())
        || options.get("apiKey").and_then(Value::as_str) != Some(expected_key.as_str())
    {
        return Err(Code::OpencodeConflict);
    }
    let headers = match version {
        Version::V1 => options.get("headers"),
        Version::V2 => entry.get("headers"),
    }
    .and_then(Value::as_object)
    .ok_or(Code::OpencodeConflict)?;
    if headers.len() != 1
        || headers.get("X-ModelRouter-Client").and_then(Value::as_str) != Some("opencode")
    {
        return Err(Code::OpencodeConflict);
    }
    Ok(())
}

pub(super) fn quota_agents(target: &Target) -> Result<Vec<QuotaAgentFile>, Code> {
    let format = config_format(&target.path)?;
    let current = read_target(&target.path)?;
    let Some(raw) = current.raw else {
        return Err(Code::OpencodeTargetMissing);
    };
    let value = document::parse(&raw, format)?.value;
    let mut ids = BTreeSet::new();
    for key in ["agent", "agents"] {
        if let Some(agents) = value.get(key).and_then(Value::as_object) {
            ids.extend(agents.keys().cloned());
        }
    }
    let mut agents = Vec::new();
    for id in ids {
        if !safe_agent_id(&id) {
            continue;
        }
        let Some((agent, source)) = agent_source(&value, &id) else {
            continue;
        };
        let Some(agent) = agent.as_object() else {
            continue;
        };
        let (current, _, _) = legacy_agent_model(agent, source);
        agents.push(QuotaAgentFile {
            agent_id: id,
            current,
        });
    }
    Ok(agents)
}

// Enabling an automatic binding is a settings decision, but it is authorized
// only when the selected file's current Agent value is exactly the Router
// reference the binding will later require. The fallback must stay compatible
// with any V1 separate `variant` member, because switching may change only `model`.
fn quota_model_parts(value: &str) -> (String, Option<String>) {
    let (model, variant) = split_model_variant(value);
    (
        model.unwrap_or_default().to_owned(),
        variant.map(str::to_owned),
    )
}

// Build one single-field plan for the automatic fallback. The caller already
// approved the binding and passed its exact Router and fallback values.
fn quota_switch_plan(
    baseline: &Baseline,
    agent_id: &str,
    proof: &QuotaRouterTarget<'_>,
    fallback: &str,
) -> Result<Plan, Code> {
    let router = proof.model;
    if !safe_agent_id(agent_id)
        || quota_route_id(router).is_none()
        || !quota_is_opencode_ref(fallback)
        || router == fallback
    {
        return Err(Code::OpencodeUnsupported);
    }
    let Some(raw) = &baseline.raw else {
        return Err(Code::OpencodeTargetMissing);
    };
    quota_verify_router_target(&baseline.value, agent_id, proof)?;
    let (_, source) = agent_source(&baseline.value, agent_id).ok_or(Code::OpencodeUnsupported)?;

    // V1 keeps `variant` in its own field. The stored binding was accepted only
    // when the fallback variant matches the Router reference, so this write
    // leaves the variant member untouched. V2 carries the variant inline.
    let written = if source == "agent" {
        let (_, router_variant) = split_model_variant(router);
        let (model, fallback_variant) = quota_model_parts(fallback);
        if router_variant != fallback_variant.as_deref() {
            return Err(Code::OpencodeUnsupported);
        }
        model
    } else {
        fallback.to_owned()
    };
    let field = ModelField::Agent {
        agent_id: agent_id.to_owned(),
    };
    let path = field_path(&field, &baseline.value);
    if path.len() != 3 || path[0] != source || path[2] != "model" {
        return Err(Code::OpencodeUnsupported);
    }
    let change = UndoField {
        path: path.clone(),
        before: get_path(&baseline.value, &path).cloned(),
        after: Some(Value::String(written)),
    };
    let next = document::apply(
        raw,
        baseline.format,
        &[FieldChange {
            path: change.path.clone(),
            value: change.after.clone(),
        }],
    )?;
    document::parse(&next, baseline.format)?;
    // Prove the write is exactly one model field and that the resulting value
    // resolves to the approved fallback (the V1 variant member is untouched).
    let next_value = document::parse(&next, baseline.format)?.value;
    let Some((agent, next_source)) = agent_source(&next_value, agent_id) else {
        return Err(Code::OpencodeConflict);
    };
    let Some(agent) = agent.as_object() else {
        return Err(Code::OpencodeConflict);
    };
    let (effective, editable, _) = legacy_agent_model(agent, next_source);
    if !editable || effective.as_deref() != Some(fallback) {
        return Err(Code::OpencodeConflict);
    }
    let sibling = sibling_guard(&baseline.target)?;
    let plan = Plan {
        id: String::new(),
        baseline_id: baseline.id.clone(),
        target: baseline.target.clone(),
        directory: baseline.directory,
        missing_parent: baseline.missing_parent,
        original: baseline.raw.clone(),
        original_stamp: baseline.stamp.clone(),
        next,
        fields: vec![change],
        auto: Vec::new(),
        owned_plugin: None,
        settings: baseline.settings.clone(),
        route: None,
        check: None,
        sibling,
    };
    Ok(plan)
}

#[derive(Clone, Debug)]
pub(super) struct QuotaSwitchWrite {
    pub(super) undo_id: String,
    pub(super) at: u64,
    pub(super) projection: Box<ConfigProjection>,
}

#[derive(Debug, PartialEq, Eq)]
pub(super) enum QuotaSwitchFailure {
    NotPublished(Code),
    Uncertain,
}

impl From<Code> for QuotaSwitchFailure {
    fn from(code: Code) -> Self {
        Self::NotPublished(code)
    }
}

// One attempt; only a proved pre-publication failure may be retried.
pub(super) fn quota_switch(
    store: &SettingsStore,
    plans: &mut super::PlanState,
    target: Target,
    agent_id: &str,
    proof: &QuotaRouterTarget<'_>,
    fallback: &str,
) -> Result<QuotaSwitchWrite, QuotaSwitchFailure> {
    let id = plans.editor.next_id()?;
    let baseline = read_selected_baseline(store, plans, target, id)?;
    let plan = quota_switch_plan(&baseline, agent_id, proof, fallback)?;
    if store.get()? != baseline.settings {
        return Err(stale().into());
    }
    let mut publication_attempted = false;
    let undo_id = match plans
        .publish_selected(|| publish_plan_tracked(store, &plan, Some(&mut publication_attempted)))
    {
        Ok(id) => id,
        Err(error) => {
            // The file we read is now different. Never retry with the old
            // values; the caller re-reads and revalidates the exact Agent.
            plans.editor.invalidate();
            return Err(if publication_attempted {
                QuotaSwitchFailure::Uncertain
            } else {
                error.into()
            });
        }
    };
    plans.editor.invalidate();
    (|| -> Result<_, Code> {
        let id = plans.editor.next_id()?;
        let baseline = read_selected_baseline(store, plans, plan.target.clone(), id)?;
        let saved_projection = projection(&baseline, Some(undo_id.clone()))?;
        let at = super::quota::now_ms()?;
        plans.editor.baseline = Some(baseline);
        Ok(QuotaSwitchWrite {
            undo_id,
            at,
            projection: Box::new(saved_projection),
        })
    })()
    .map_err(|_| QuotaSwitchFailure::Uncertain)
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::settings::CoreOwnership;
    use std::path::PathBuf;
    use std::sync::Arc;

    struct Idle;
    impl CoreOwnership for Idle {
        fn with_running(
            &self,
            update: &mut dyn FnMut(bool) -> Result<(), crate::manager::ManagerError>,
        ) -> Result<(), crate::manager::ManagerError> {
            update(false)
        }
    }

    struct Fixture {
        root: tempfile::TempDir,
        path: PathBuf,
        store: SettingsStore,
    }

    impl Fixture {
        fn new(name: &str, raw: &[u8]) -> Self {
            let root = tempfile::tempdir().unwrap();
            let home = root.path().join("home");
            let config = root.path().join("config");
            let state = root.path().join("state");
            for dir in [&home, &config, &state] {
                std::fs::create_dir_all(dir).unwrap();
            }
            let path = state.join(name);
            if !raw.is_empty() {
                std::fs::write(&path, raw).unwrap();
            }
            let store = SettingsStore::new(home, config, Arc::new(Idle));
            Self { root, path, store }
        }
        fn target(&self) -> Target {
            Target {
                path: self.path.clone(),
                is_default: false,
                chosen: true,
                missing: false,
                generation: "1".into(),
            }
        }
        fn default_target(&self) -> Target {
            Target {
                path: self.path.clone(),
                is_default: true,
                chosen: true,
                missing: false,
                generation: "1".into(),
            }
        }
        fn baseline(&self, id: &str) -> Baseline {
            read_baseline(&self.store, self.target(), id.into()).unwrap()
        }
    }

    fn provider() -> Value {
        json!({
            "package": "@opencode/ai/providers/openai-compatible/responses",
            "name": "Sluice",
            "settings": {
                "baseURL": "http://127.0.0.1:19002/v1",
                "apiKey": "{file:/fixture/state/data-token}"
            },
            "headers": {"X-ModelRouter-Client": "opencode"},
            "models": {
                "build": {
                    "name": "build",
                    "package": "@opencode/ai/providers/openai-compatible/responses",
                    "limit": {"context": 200000, "output": 100000},
                    "capabilities": {
                        "tools": true,
                        "input": ["text", "image"],
                        "output": ["text"],
                        "reasoning": {"supported": true}
                    }
                }
            }
        })
    }

    fn managed_fixture() -> Fixture {
        Fixture::new(
            "opencode.jsonc",
            br#"{
  // keep root comment
  "model": "local-router/build",
  "providers": {
    "other": {"package": "other", "settings": {"apiKey": "SECRET_SENTINEL"}}
  },
  "plugins": [
    // keep plugin comment
    {"package": "/synthetic/existing", "options": {"keep": true}}
  ],
  "unknownRoot": "KEEP"
}
"#,
        )
    }

    #[test]
    fn projection_and_merge_keep_private_fields() {
        let raw = br#"{
  // keep this comment
  "model": "openai/gpt-5",
  "agents": {
    "coder": {"mode": "primary", "model": {"providerID": "sluice", "model": "build", "variant": "high"}, "prompt": "PRIVATE_SENTINEL"},
    "sub": {"model": "openai/x"}
  },
  "providers": {
    "other": {"options": {"apiKey": "{env:PRIVATE_SENTINEL}", "headers": {"Authorization": "Bearer PRIVATE_SENTINEL"}}, "unknown": {"x": "PRIVATE_SENTINEL"}},
    "sluice": {
      "package": "old",
      "settings": {"baseURL": "http://127.0.0.1:1/v1", "apiKey": "{file:/secret}", "custom": "KEEP"},
      "headers": {"X-ModelRouter-Client": "wrong", "X-Custom": "KEEP"},
      "models": {
        "build": {"name": "old", "limit": {"context": 1, "output": 2}, "variants": {"high": {}}, "headers": {"X-Secret": "PRIVATE_SENTINEL"}},
        "extra": {"name": "KEEP", "variants": {"x": {}}}
      },
      "unknown": "KEEP"
    }
  },
  "unknownRoot": {"authorization": "PRIVATE_SENTINEL", "file": "{file:/secret}"}
}
"#;
        let fixture = Fixture::new("opencode.jsonc", raw);
        let baseline = fixture.baseline("1");
        let projected = projection(&baseline, None).unwrap();
        let encoded = serde_json::to_string(&projected).unwrap();
        assert!(!encoded.contains("PRIVATE_SENTINEL"));
        assert!(!encoded.contains("Authorization"));
        assert!(!encoded.contains("{file:"));
        let coder = projected
            .fields
            .iter()
            .find(|field| {
                field.field
                    == ModelField::Agent {
                        agent_id: "coder".into(),
                    }
            })
            .unwrap();
        assert_eq!(coder.value.as_deref(), Some("sluice/build#high"));
        assert!(coder.editable);
        assert_eq!(
            projected.router_models,
            vec![
                "sluice/build",
                "sluice/build#high",
                "sluice/extra",
                "sluice/extra#x"
            ]
        );
        assert!(projected.router_ready);

        let generated = provider();
        let changes = merge_router_owned(&baseline.value, &generated).unwrap();
        let fields: Vec<FieldChange> = changes
            .iter()
            .map(|change| FieldChange {
                path: change.path.clone(),
                value: change.after.clone(),
            })
            .collect();
        let next = document::apply(raw, Format::Jsonc, &fields).unwrap();
        let text = String::from_utf8(next.clone()).unwrap();
        assert!(text.contains("// keep this comment"));
        assert!(text.contains("\"X-Custom\": \"KEEP\""));
        assert!(text.contains("\"extra\""));
        assert!(text.contains("\"variants\""));
        assert!(text.contains("\"custom\": \"KEEP\""));
        assert!(text.contains("\"unknown\": \"KEEP\""));
        assert!(text.contains("PRIVATE_SENTINEL"));
        let parsed = document::parse(&next, Format::Jsonc).unwrap().value;
        assert_eq!(
            parsed["providers"]["sluice"]["package"],
            "@opencode/ai/providers/openai-compatible/responses"
        );
        assert_eq!(
            parsed["providers"]["sluice"]["settings"]["baseURL"],
            "http://127.0.0.1:19002/v1"
        );
        assert_eq!(
            parsed["providers"]["sluice"]["models"]["extra"]["name"],
            "KEEP"
        );
        assert_eq!(
            parsed["providers"]["sluice"]["models"]["build"]["variants"]["high"],
            json!({})
        );

        let edits = vec![
            ModelEdit {
                field: ModelField::Root,
                value: Some("openai/new".into()),
            },
            ModelEdit {
                field: ModelField::Agent {
                    agent_id: "coder".into(),
                },
                value: Some("sluice/build#high".into()),
            },
        ];
        let (plan, _) = build_edit_plan(
            &baseline,
            "2".into(),
            "draft".into(),
            &edits,
            false,
            None,
            EntryOwnership::Proven,
        )
        .unwrap();
        let parsed = document::parse(&plan.next, Format::Jsonc).unwrap().value;
        assert_eq!(parsed["agents"]["coder"]["model"]["providerID"], "sluice");
        assert_eq!(parsed["agents"]["coder"]["model"]["variant"], "high");
        assert_eq!(parsed["model"], "openai/new");
    }

    #[test]
    fn provider_sync_keeps_a_per_route_protocol_choice() {
        let raw = br#"{"providers":{"sluice":{"package":"@opencode/ai/providers/openai-compatible/responses","settings":{"baseURL":"http://127.0.0.1:19002/v1","apiKey":"{file:/fixture/state/data-token}"},"headers":{"X-ModelRouter-Client":"opencode"},"models":{"build":{"name":"build","package":"@opencode/ai/providers/openai-compatible","limit":{"context":200000,"output":100000},"capabilities":{"tools":true,"input":["text","image"],"output":["text"],"reasoning":{"supported":true}}}}}}}"#;
        let fixture = Fixture::new("opencode.json", raw);
        let baseline = fixture.baseline("1");
        let changes = merge_router_owned(&baseline.value, &provider()).unwrap();
        assert!(!changes.iter().any(|change| {
            change.path
                == vec![
                    "providers".to_string(),
                    "sluice".to_string(),
                    "models".to_string(),
                    "build".to_string(),
                    "package".to_string(),
                ]
        }));
        assert_eq!(
            baseline.value["providers"]["sluice"]["models"]["build"]["package"],
            "@opencode/ai/providers/openai-compatible"
        );
    }

    #[test]
    fn merge_declared_route_accepts_an_untouched_model_for_every_router_id() {
        let generated = provider();
        for id in ROUTER_PROVIDERS {
            let mut entry = generated.clone();
            entry["models"]["build"]
                .as_object_mut()
                .unwrap()
                .remove("package");
            let raw = serde_json::to_vec(&json!({"providers": {id: entry}})).unwrap();
            let fixture = Fixture::new("opencode.json", &raw);
            let baseline = fixture.baseline("1");
            let reference = RouterRef {
                provider: id,
                route: "build",
                variant: None,
            };
            let ownership = if id == ROUTER_PROVIDER {
                EntryOwnership::Proven
            } else {
                EntryOwnership::Absent
            };
            let mut changes = Vec::new();
            merge_declared_route(
                &mut changes,
                &baseline.value,
                &generated,
                &reference,
                ownership,
            )
            .unwrap();
            assert!(changes.is_empty(), "{id}: {changes:?}");
        }
    }

    #[test]
    fn merge_declared_route_keeps_an_existing_per_route_protocol_choice() {
        let generated = provider();
        let live_model = generated["models"]["build"].as_object().unwrap();
        let mut declaration = route_declaration(Version::V2, live_model).unwrap();
        declaration.as_object_mut().unwrap().remove("package");
        let mut entry = generated.clone();
        entry["models"] = json!({"build": declaration});
        let raw = serde_json::to_vec(&json!({"providers": {"sluice": entry}})).unwrap();
        let fixture = Fixture::new("opencode.json", &raw);
        let baseline = fixture.baseline("1");
        let reference = RouterRef {
            provider: ROUTER_PROVIDER,
            route: "build",
            variant: None,
        };
        let mut changes = Vec::new();
        merge_declared_route(
            &mut changes,
            &baseline.value,
            &generated,
            &reference,
            EntryOwnership::Proven,
        )
        .unwrap();
        assert!(changes.is_empty());

        // The user's settings-page choice may differ from Core's current first
        // target; re-picking that route must preserve it, not reject the edit.
        let mut chosen = declaration.clone();
        chosen["package"] = json!(CHAT_PACKAGE);
        let mut entry = generated.clone();
        entry["models"] = json!({"build": chosen});
        let raw = serde_json::to_vec(&json!({"providers": {"sluice": entry}})).unwrap();
        let fixture = Fixture::new("opencode.json", &raw);
        let baseline = fixture.baseline("1");
        merge_declared_route(
            &mut Vec::new(),
            &baseline.value,
            &generated,
            &reference,
            EntryOwnership::Proven,
        )
        .unwrap();
    }

    #[test]
    fn route_protocol_switch_writes_one_model_package_and_keeps_agent_refs() {
        let raw = br#"{
  "model": "sluice/build",
  "agents": {"reviewer": {"mode": "subagent", "model": "sluice/reviewer"}},
  "providers": {
    "sluice": {
      "package": "@opencode/ai/providers/openai-compatible/responses",
      "settings": {"baseURL": "http://127.0.0.1:19002/v1", "apiKey": "{file:/fixture/state/data-token}"},
      "headers": {"X-ModelRouter-Client": "opencode"},
      "models": {
        "build": {"name": "build", "limit": {"context": 1000, "output": 100}, "capabilities": {"tools": true, "input": ["text"], "output": ["text"], "reasoning": {"supported": true}}},
        "reviewer": {"name": "reviewer", "limit": {"context": 1000, "output": 100}, "capabilities": {"tools": true, "input": ["text"], "output": ["text"], "reasoning": {"supported": true}}}
      }
    }
  }
}"#;
        let fixture = Fixture::new("opencode.json", raw);
        let baseline = fixture.baseline("1");
        let projected = projection(&baseline, None).unwrap();
        assert_eq!(
            projected
                .route_protocols
                .iter()
                .map(|row| (row.route.as_str(), row.protocol))
                .collect::<Vec<_>>(),
            vec![
                ("build", Some(RouteProtocol::Responses)),
                ("reviewer", Some(RouteProtocol::Responses)),
            ]
        );

        let edit = RouteProtocolEdit {
            route: "reviewer".into(),
            protocol: RouteProtocol::Chat,
        };
        let (plan, preview) = build_edit_plan_ext(
            &baseline,
            "2".into(),
            "draft".into(),
            &[],
            false,
            None,
            EntryOwnership::Proven,
            &[],
            &[edit],
        )
        .unwrap();
        assert_eq!(plan.fields.len(), 1);
        assert_eq!(
            plan.fields[0].path,
            ["providers", "sluice", "models", "reviewer", "package"]
        );
        assert_eq!(
            plan.fields[0].after,
            Some(json!("@opencode/ai/providers/openai-compatible"))
        );
        assert!(preview.lines.iter().any(|line| line.contains("协议")));
        let next = document::parse(&plan.next, Format::Json).unwrap().value;
        assert_eq!(next["model"], "sluice/build");
        assert_eq!(next["agents"]["reviewer"]["model"], "sluice/reviewer");
        assert!(next["providers"]["sluice"]["models"]["build"]
            .get("package")
            .is_none());
        assert_eq!(
            next["providers"]["sluice"]["models"]["reviewer"]["package"],
            "@opencode/ai/providers/openai-compatible"
        );

        // Selecting the provider-level package again removes the override, so
        // the previous provider declaration becomes authoritative again.
        let round_trip = Baseline {
            raw: Some(plan.next.clone()),
            value: next,
            ..baseline
        };
        let (undo, _) = build_edit_plan_ext(
            &round_trip,
            "3".into(),
            "draft".into(),
            &[],
            false,
            None,
            EntryOwnership::Proven,
            &[],
            &[RouteProtocolEdit {
                route: "reviewer".into(),
                protocol: RouteProtocol::Responses,
            }],
        )
        .unwrap();
        assert_eq!(undo.fields.len(), 1);
        assert_eq!(undo.fields[0].after, None);
        let restored = document::parse(&undo.next, Format::Json).unwrap().value;
        assert_eq!(restored, document::parse(raw, Format::Json).unwrap().value);
    }

    #[test]
    fn full_sync_keeps_an_existing_inherited_route_runtime() {
        // The file inherits Responses for `build` from the provider package.
        // Core now reports a different first target for the same route; a sync
        // must not pin that new default and silently change the runtime. The
        // same holds after the settings page reset an override: the route is
        // inherited again and stays inherited.
        let raw = br#"{"providers":{"sluice":{"package":"@opencode/ai/providers/openai-compatible/responses","settings":{"baseURL":"http://127.0.0.1:19002/v1","apiKey":"{file:/fixture/state/data-token}"},"headers":{"X-ModelRouter-Client":"opencode"},"models":{"build":{"name":"build","limit":{"context":1,"output":1},"capabilities":{"tools":true,"input":["text"],"output":["text"],"reasoning":{"supported":true}}},"reviewer":{"name":"old","package":"@opencode/ai/providers/openai-compatible/responses","limit":{"context":1,"output":1},"capabilities":{"tools":true,"input":["text"],"output":["text"],"reasoning":{"supported":true}}}}}}}"#;
        let fixture = Fixture::new("opencode.json", raw);
        let baseline = fixture.baseline("1");
        let mut generated = provider();
        generated["models"]["build"]["package"] = json!(CHAT_PACKAGE);
        generated["models"]["reviewer"] = json!({
            "name": "reviewer",
            "package": CHAT_PACKAGE,
            "limit": {"context": 1, "output": 1},
            "capabilities": {"tools": true, "input": ["text"], "output": ["text"], "reasoning": {"supported": true}}
        });
        let changes = merge_router_owned(&baseline.value, &generated).unwrap();
        for route in ["build", "reviewer"] {
            assert!(
                !changes.iter().any(|change| change.path
                    == vec![
                        "providers".to_string(),
                        "sluice".to_string(),
                        "models".to_string(),
                        route.to_string(),
                        "package".to_string(),
                    ]),
                "{route}: {changes:?}"
            );
        }
        // Only a route this sync introduces gets a seeded package.
        let mut new_route = generated.clone();
        new_route["models"]["added"] = json!({
            "name": "added",
            "package": CHAT_PACKAGE,
            "limit": {"context": 1, "output": 1},
            "capabilities": {"tools": true, "input": ["text"], "output": ["text"], "reasoning": {"supported": true}}
        });
        let changes = merge_router_owned(&baseline.value, &new_route).unwrap();
        assert!(changes.iter().any(|change| change.path
            == vec![
                "providers".to_string(),
                "sluice".to_string(),
                "models".to_string(),
                "added".to_string(),
                "package".to_string(),
            ]));
    }

    #[test]
    fn route_protocol_projection_skips_non_route_keys_and_keeps_unknown_read_only() {
        let raw = br#"{"providers":{"sluice":{"package":"@opencode/ai/providers/openai-compatible/responses","settings":{"baseURL":"http://127.0.0.1:19002/v1","apiKey":"{file:/fixture/state/data-token}"},"headers":{"X-ModelRouter-Client":"opencode"},"models":{"build":{"name":"build"},"Reviewer":{"name":"not a route"},"other":{"name":"other","package":"@opencode/ai/providers/anthropic-messages"},"unknown":{"name":"unknown","package":42}}}}}"#;
        let fixture = Fixture::new("opencode.json", raw);
        let projected = projection(&fixture.baseline("1"), None).unwrap();
        assert_eq!(
            projected
                .route_protocols
                .iter()
                .map(|row| (row.route.as_str(), row.protocol))
                .collect::<Vec<_>>(),
            vec![
                // build inherits Responses; other has an explicit unknown
                // runtime and must not be reported as the provider fallback.
                ("build", Some(RouteProtocol::Responses)),
                ("other", None),
                ("unknown", None),
            ]
        );
    }

    #[test]
    fn route_protocol_effective_value_uses_provider_fallback_and_v1_stays_out() {
        let raw = br#"{"providers":{"sluice":{"package":"@opencode/ai/providers/openai-compatible/responses","settings":{"baseURL":"http://127.0.0.1:19002/v1","apiKey":"{file:/fixture/state/data-token}"},"headers":{"X-ModelRouter-Client":"opencode"},"models":{"build":{"name":"build","limit":{"context":1,"output":1},"capabilities":{"tools":true,"input":["text"],"output":["text"],"reasoning":{"supported":true}}},"reviewer":{"name":"reviewer","package":"@opencode/ai/providers/openai-compatible","limit":{"context":1,"output":1},"capabilities":{"tools":true,"input":["text"],"output":["text"],"reasoning":{"supported":true}}}}}}}"#;
        let fixture = Fixture::new("opencode.json", raw);
        let baseline = fixture.baseline("1");
        let projected = projection(&baseline, None).unwrap();
        assert_eq!(
            projected
                .route_protocols
                .iter()
                .map(|row| (row.route.as_str(), row.protocol))
                .collect::<Vec<_>>(),
            vec![
                ("build", Some(RouteProtocol::Responses)),
                ("reviewer", Some(RouteProtocol::Chat)),
            ]
        );
        let mut changes = Vec::new();
        apply_route_protocols(
            &mut changes,
            &baseline.value,
            &[RouteProtocolEdit {
                route: "build".into(),
                protocol: RouteProtocol::Responses,
            }],
        )
        .unwrap();
        assert!(changes.is_empty());

        let v1 = json!({"provider":{"sluice":{"npm":V1_PACKAGE,"models":{"build":{}}}}});
        assert_eq!(
            apply_route_protocols(
                &mut Vec::new(),
                &v1,
                &[RouteProtocolEdit {
                    route: "build".into(),
                    protocol: RouteProtocol::Chat,
                }],
            ),
            Err(Code::OpencodeUnsupported)
        );
    }

    #[test]
    fn merge_declared_route_accepts_a_legacy_model_without_package() {
        let raw = br#"{"providers":{"sluice":{"package":"@opencode/ai/providers/openai-compatible/responses","settings":{"baseURL":"http://127.0.0.1:19002/v1","apiKey":"{file:/fixture/state/data-token}"},"headers":{"X-ModelRouter-Client":"opencode"},"models":{"build":{"name":"build","limit":{"context":200000,"output":100000},"capabilities":{"tools":true,"input":["text","image"],"output":["text"],"reasoning":{"supported":true}}}}}}}"#;
        let fixture = Fixture::new("opencode.json", raw);
        let baseline = fixture.baseline("1");
        let mut changes = Vec::new();
        merge_declared_route(
            &mut changes,
            &baseline.value,
            &provider(),
            &RouterRef {
                provider: ROUTER_PROVIDER,
                route: "build",
                variant: None,
            },
            EntryOwnership::Proven,
        )
        .unwrap();
        assert!(changes.is_empty());
    }

    #[test]
    fn merge_preserves_an_explicit_chat_runtime() {
        let raw = br#"{"providers":{"sluice":{"package":"@opencode/ai/providers/openai-compatible","settings":{"baseURL":"http://127.0.0.1:1/v1","apiKey":"old"},"models":{"old":{}}}}}"#;
        let fixture = Fixture::new("opencode.json", raw);
        let baseline = fixture.baseline("1");
        let changes = merge_router_owned(&baseline.value, &provider()).unwrap();
        assert!(!changes.iter().any(|change| {
            change.path
                == vec![
                    "providers".to_string(),
                    "sluice".to_string(),
                    "package".to_string(),
                ]
        }));
        let fields: Vec<FieldChange> = changes
            .iter()
            .map(|change| FieldChange {
                path: change.path.clone(),
                value: change.after.clone(),
            })
            .collect();
        let next = document::apply(raw, Format::Json, &fields).unwrap();
        let parsed = document::parse(&next, Format::Json).unwrap().value;
        assert_eq!(
            parsed["providers"]["sluice"]["package"],
            "@opencode/ai/providers/openai-compatible"
        );
        assert_eq!(
            parsed["providers"]["sluice"]["models"]["build"]["package"],
            "@opencode/ai/providers/openai-compatible/responses"
        );
        assert_eq!(
            parsed["providers"]["sluice"]["settings"]["baseURL"],
            "http://127.0.0.1:19002/v1"
        );
        // The cache workaround is no longer generated, and an existing entry
        // keeps whatever the user wrote.
        assert!(parsed["providers"]["sluice"]["settings"]
            .get("include")
            .is_none());
        assert!(parsed["providers"]["sluice"].get("compatibility").is_none());
        assert!(parsed["providers"]["sluice"]["models"]["build"].is_object());
    }

    #[test]
    fn fresh_creation_takes_the_cli_provider_name_and_every_model() {
        let mut generated = provider();
        generated["models"]["reviewer"] = json!({
            "name": "reviewer",
            "package": "@opencode/ai/providers/openai-compatible",
            "limit": {"context": 1000, "output": 100},
            "capabilities": {"tools": true, "input": ["text"], "output": ["text"], "reasoning": {"supported": true}}
        });
        let fixture = Fixture::new("opencode.json", b"{}");
        let baseline = fixture.baseline("1");
        let changes = merge_router(&baseline.value, &generated).unwrap();
        let fields: Vec<FieldChange> = changes
            .iter()
            .map(|change| FieldChange {
                path: change.path.clone(),
                value: change.after.clone(),
            })
            .collect();
        let next = document::apply(b"{}", Format::Json, &fields).unwrap();
        let parsed = document::parse(&next, Format::Json).unwrap().value;
        // Complete provider parity with `sluice integrate opencode`: the same
        // name, connection, headers and every route, not only one model.
        assert_eq!(parsed["providers"]["sluice"], generated);
        assert_eq!(parsed["providers"]["sluice"]["name"], "Sluice");
        assert_eq!(
            parsed["providers"]["sluice"]["models"]
                .as_object()
                .map(|models| models.len()),
            Some(2)
        );

        // An existing entry keeps its own display name.
        let existing = br#"{"providers":{"sluice":{"name":"Mine","package":"@opencode/ai/providers/openai-compatible/responses","settings":{"baseURL":"http://127.0.0.1:19002/v1","apiKey":"{file:/fixture/state/data-token}"},"headers":{"X-ModelRouter-Client":"opencode"},"models":{"old":{}}}}}"#;
        let fixture = Fixture::new("opencode.json", existing);
        let baseline = fixture.baseline("1");
        let changes = merge_router_owned(&baseline.value, &provider()).unwrap();
        assert!(!changes.iter().any(|change| change.path
            == vec![
                "providers".to_string(),
                "sluice".to_string(),
                "name".to_string(),
            ]));
    }

    #[test]
    fn fresh_empty_provider_matches_cli_without_filling_existing_entries() {
        let generated: Value = serde_json::from_str(include_str!(
            "../../../../../testdata/model-capabilities/opencode-v2-empty-provider.json"
        ))
        .unwrap();
        let raw = b"{}";
        let changes = merge_router(&json!({}), &generated).unwrap();
        let fields: Vec<FieldChange> = changes
            .into_iter()
            .map(|change| FieldChange {
                path: change.path,
                value: change.after,
            })
            .collect();
        let next = document::apply(raw, Format::Json, &fields).unwrap();
        let parsed = document::parse(&next, Format::Json).unwrap().value;
        assert_eq!(parsed["providers"]["sluice"], generated);

        let mut existing = generated.clone();
        existing.as_object_mut().unwrap().remove("models");
        assert!(
            merge_router_owned(&json!({"providers": {"sluice": existing}}), &generated)
                .unwrap()
                .is_empty()
        );
    }

    #[test]
    fn merge_preserves_explicit_cache_members_byte_for_byte() {
        let raw = br#"{"providers":{"sluice":{"package":"@opencode/ai/providers/openai-compatible/responses","settings":{"baseURL":"http://127.0.0.1:1/v1","apiKey":"old","include":["reasoning.encrypted_content"]},"compatibility":{"requireFinishReason":false,"supportsPromptCacheKey":true},"models":{"old":{}}}}}"#;
        let fixture = Fixture::new("opencode.json", raw);
        let baseline = fixture.baseline("1");
        let changes = merge_router_owned(&baseline.value, &provider()).unwrap();
        assert!(!changes.iter().any(|change| {
            change
                .path
                .last()
                .is_some_and(|key| matches!(key.as_str(), "include" | "supportsPromptCacheKey"))
        }));
        assert!(!changes.iter().any(|change| change.path
            == vec![
                "providers".to_string(),
                "sluice".to_string(),
                "compatibility".to_string(),
                "requireFinishReason".to_string(),
            ]));
        // A non-object compatibility member is still a structural conflict,
        // not a silent overwrite.
        let raw = br#"{"providers":{"sluice":{"package":"@opencode/ai/providers/openai-compatible/responses","settings":{"baseURL":"http://127.0.0.1:1/v1","apiKey":"old"},"compatibility":true,"models":{"old":{}}}}}"#;
        let fixture = Fixture::new("opencode.json", raw);
        let baseline = fixture.baseline("1");
        assert_eq!(
            merge_router_owned(&baseline.value, &provider()).err(),
            Some(Code::OpencodeConflict)
        );
    }

    #[test]
    fn merge_preserves_an_explicit_include_setting() {
        let raw = br#"{"providers":{"sluice":{"package":"@opencode/ai/providers/openai-compatible/responses","settings":{"baseURL":"http://127.0.0.1:1/v1","apiKey":"old","include":["reasoning.encrypted_content"]},"models":{"old":{}}}}}"#;
        let fixture = Fixture::new("opencode.json", raw);
        let baseline = fixture.baseline("1");
        let changes = merge_router_owned(&baseline.value, &provider()).unwrap();
        assert!(!changes
            .iter()
            .any(|change| change.path.last().is_some_and(|key| key == "include")));
    }

    fn provider_v1() -> Value {
        json!({
            "npm": "@ai-sdk/openai-compatible",
            "name": "Sluice",
            "options": {
                "baseURL": "http://127.0.0.1:19002/v1",
                "apiKey": "{file:/fixture/state/data-token}",
                "headers": {"X-ModelRouter-Client": "opencode"}
            },
            "models": {
                "build": {
                    "name": "build",
                    "limit": {"context": 200000, "output": 100000},
                    "tool_call": true,
                    "reasoning": true,
                    "modalities": {"input": ["text", "image"], "output": ["text"]}
                }
            }
        })
    }

    #[test]
    fn merge_v2_capabilities_are_leafwise_and_keep_other_members_and_comments() {
        let raw = br#"{
  "providers": {
    "sluice": {
      "package": "@opencode/ai/providers/openai-compatible/responses",
      "settings": {"baseURL": "http://127.0.0.1:1/v1", "apiKey": "old"},
      "models": {
        "build": {
          "name": "old",
          /* keep capabilities comment */
          "capabilities": {
            "tools": false,
            /* keep reasoning comment */
            "reasoning": {"supported": false, "effort": "high"},
            "attachment": true
          },
          "variants": {"high": {}},
          "unknown": "KEEP"
        },
        "extra": {"name": "KEEP", "capabilities": {"tools": false}}
      }
    }
  }
}"#;
        let fixture = Fixture::new("opencode.jsonc", raw);
        let baseline = fixture.baseline("1");
        let changes = merge_router_owned(&baseline.value, &provider()).unwrap();
        let capability_paths: Vec<_> = changes
            .iter()
            .filter(|change| change.path.get(4).map(String::as_str) == Some("capabilities"))
            .map(|change| change.path[5..].join("."))
            .collect();
        assert_eq!(
            capability_paths,
            vec!["tools", "input", "output", "reasoning.supported"]
        );
        assert!(!changes
            .iter()
            .any(|change| change.path.get(3).map(String::as_str) == Some("extra")));
        let fields: Vec<FieldChange> = changes
            .iter()
            .map(|change| FieldChange {
                path: change.path.clone(),
                value: change.after.clone(),
            })
            .collect();
        let next = document::apply(raw, Format::Jsonc, &fields).unwrap();
        let text = String::from_utf8(next.clone()).unwrap();
        assert!(text.contains("/* keep capabilities comment */"));
        assert!(text.contains("/* keep reasoning comment */"));
        let parsed = document::parse(&next, Format::Jsonc).unwrap().value;
        let build = &parsed["providers"]["sluice"]["models"]["build"];
        assert_eq!(build["capabilities"]["tools"], json!(true));
        assert_eq!(build["capabilities"]["input"], json!(["text", "image"]));
        assert_eq!(build["capabilities"]["output"], json!(["text"]));
        assert_eq!(build["capabilities"]["reasoning"]["supported"], json!(true));
        assert_eq!(build["capabilities"]["reasoning"]["effort"], "high");
        assert_eq!(build["capabilities"]["attachment"], json!(true));
        assert_eq!(build["variants"], json!({"high": {}}));
        assert_eq!(build["unknown"], "KEEP");
        assert_eq!(
            parsed["providers"]["sluice"]["models"]["extra"],
            json!({"name": "KEEP", "capabilities": {"tools": false}})
        );

        // A text-only advertisement is written as such instead of being
        // normalized to the previous image-capable claim.
        let mut text_only = provider();
        text_only["models"]["build"]["capabilities"]["input"] = json!(["text"]);
        let changes = merge_router_owned(&baseline.value, &text_only).unwrap();
        let fields: Vec<FieldChange> = changes
            .iter()
            .map(|change| FieldChange {
                path: change.path.clone(),
                value: change.after.clone(),
            })
            .collect();
        let parsed = document::parse(
            &document::apply(raw, Format::Jsonc, &fields).unwrap(),
            Format::Jsonc,
        )
        .unwrap()
        .value;
        assert_eq!(
            parsed["providers"]["sluice"]["models"]["build"]["capabilities"]["input"],
            json!(["text"])
        );
        assert!(!candidate_capabilities(&text_only, Version::V2).unwrap()["build"].images);
        assert!(candidate_capabilities(&provider(), Version::V2).unwrap()["build"].images);
    }

    #[test]
    fn merge_v1_capabilities_are_leafwise_and_keep_other_members_and_comments() {
        let raw = br#"{
  "provider": {
    "sluice": {
      "npm": "@ai-sdk/openai-compatible",
      "options": {"baseURL": "http://127.0.0.1:1/v1", "apiKey": "old", "headers": {"X-ModelRouter-Client": "opencode"}},
      "models": {
        "build": {
          "name": "old",
          "tool_call": false,
          /* keep modalities comment */
          "modalities": {"output": ["text"], "input": ["text"], "note": "KEEP"},
          "capabilities": {"tools": false},
          "variants": {"high": {}},
          "unknown": "KEEP"
        },
        "extra": {"name": "KEEP"}
      }
    }
  }
}"#;
        let fixture = Fixture::new("opencode.jsonc", raw);
        let baseline = fixture.baseline("1");
        let changes = merge_provider(
            &baseline.value,
            &provider_v1(),
            Version::V1,
            EntryOwnership::Proven,
        )
        .unwrap();
        let fields: Vec<FieldChange> = changes
            .iter()
            .map(|change| FieldChange {
                path: change.path.clone(),
                value: change.after.clone(),
            })
            .collect();
        let next = document::apply(raw, Format::Jsonc, &fields).unwrap();
        let text = String::from_utf8(next.clone()).unwrap();
        assert!(text.contains("/* keep modalities comment */"));
        let parsed = document::parse(&next, Format::Jsonc).unwrap().value;
        let build = &parsed["provider"]["sluice"]["models"]["build"];
        assert_eq!(build["tool_call"], json!(true));
        assert_eq!(build["reasoning"], json!(true));
        assert_eq!(build["modalities"]["input"], json!(["text", "image"]));
        assert_eq!(build["modalities"]["output"], json!(["text"]));
        assert_eq!(build["modalities"]["note"], "KEEP");
        assert_eq!(build["capabilities"], json!({"tools": false}));
        assert_eq!(build["variants"], json!({"high": {}}));
        assert_eq!(build["unknown"], "KEEP");
        assert_eq!(
            parsed["provider"]["sluice"]["models"]["extra"],
            json!({"name": "KEEP"})
        );

        let mut text_only = provider_v1();
        text_only["models"]["build"]["modalities"]["input"] = json!(["text"]);
        let changes = merge_provider(
            &baseline.value,
            &text_only,
            Version::V1,
            EntryOwnership::Proven,
        )
        .unwrap();
        let fields: Vec<FieldChange> = changes
            .iter()
            .map(|change| FieldChange {
                path: change.path.clone(),
                value: change.after.clone(),
            })
            .collect();
        let parsed = document::parse(
            &document::apply(raw, Format::Jsonc, &fields).unwrap(),
            Format::Jsonc,
        )
        .unwrap()
        .value;
        assert_eq!(
            parsed["provider"]["sluice"]["models"]["build"]["modalities"]["input"],
            json!(["text"])
        );
        assert!(!candidate_capabilities(&text_only, Version::V1).unwrap()["build"].images);
    }

    #[test]
    fn merge_refuses_incompatible_capability_shapes_instead_of_replacing_objects() {
        let generated = provider();
        for body in [
            json!({"providers":{"sluice":{"models":{"build":{"capabilities":[]}}}}}),
            json!({"providers":{"sluice":{"models":{"build":{"capabilities":{"reasoning":true}}}}}}),
            json!({"providers":{"sluice":{"models":{"build":{"capabilities":{"tools":"yes"}}}}}}),
            json!({"providers":{"sluice":{"models":{"build":{"capabilities":{"input":"text"}}}}}}),
            json!({"providers":{"sluice":{"models":{"build":{"capabilities":{"reasoning":{"supported":"yes"}}}}}}}),
        ] {
            let raw = serde_json::to_vec(&body).unwrap();
            let fixture = Fixture::new("opencode.json", &raw);
            let baseline = fixture.baseline("1");
            assert_eq!(
                merge_router(&baseline.value, &generated).err(),
                Some(Code::OpencodeConflict),
                "{body}"
            );
        }
        for body in [
            json!({"provider":{"sluice":{"models":{"build":{"modalities":[]}}}}}),
            json!({"provider":{"sluice":{"models":{"build":{"modalities":{"input":"text"}}}}}}),
            json!({"provider":{"sluice":{"models":{"build":{"tool_call":1}}}}}),
            json!({"provider":{"sluice":{"models":{"build":{"reasoning":null}}}}}),
        ] {
            let raw = serde_json::to_vec(&body).unwrap();
            let fixture = Fixture::new("opencode.json", &raw);
            let baseline = fixture.baseline("1");
            assert_eq!(
                merge_provider(
                    &baseline.value,
                    &provider_v1(),
                    Version::V1,
                    EntryOwnership::Proven
                )
                .err(),
                Some(Code::OpencodeConflict),
                "{body}"
            );
        }
    }

    #[test]
    fn merge_requires_the_exact_generated_capability_contract() {
        let mut missing: Vec<Value> = Vec::new();
        let mut generated = provider();
        generated["models"]["build"]
            .as_object_mut()
            .unwrap()
            .remove("capabilities");
        missing.push(generated);
        let mut generated = provider();
        generated["models"]["build"]["capabilities"]
            .as_object_mut()
            .unwrap()
            .remove("reasoning");
        missing.push(generated);
        let mut generated = provider();
        generated["models"]["build"]["capabilities"]["reasoning"]
            .as_object_mut()
            .unwrap()
            .remove("supported");
        missing.push(generated);
        for generated in missing {
            let fixture = Fixture::new("opencode.json", b"{}");
            let baseline = fixture.baseline("1");
            assert_eq!(
                merge_router(&baseline.value, &generated).err(),
                Some(Code::OpencodeUnsupported)
            );
        }
        let mut unknown_media: Vec<Value> = Vec::new();
        for input in [
            json!(["image"]),
            json!(["text", "audio"]),
            json!(["text", "text"]),
            json!([]),
        ] {
            let mut generated = provider();
            generated["models"]["build"]["capabilities"]["input"] = input;
            unknown_media.push(generated);
        }
        let mut generated = provider();
        generated["models"]["build"]["capabilities"]["output"] = json!(["text", "image"]);
        unknown_media.push(generated);
        let mut generated = provider();
        generated["models"]["build"]["capabilities"]["tools"] = json!("true");
        unknown_media.push(generated);
        for generated in unknown_media {
            let fixture = Fixture::new("opencode.json", b"{}");
            let baseline = fixture.baseline("1");
            assert_eq!(
                merge_router(&baseline.value, &generated).err(),
                Some(Code::OpencodeUnsupported)
            );
        }
        let mut v1 = provider_v1();
        v1["models"]["build"]
            .as_object_mut()
            .unwrap()
            .remove("tool_call");
        let fixture = Fixture::new("opencode.json", b"{}");
        let baseline = fixture.baseline("1");
        assert_eq!(
            merge_provider(&baseline.value, &v1, Version::V1, EntryOwnership::Proven).err(),
            Some(Code::OpencodeUnsupported)
        );
        let mut v1 = provider_v1();
        v1["models"]["build"]["modalities"]["input"] = json!(["text", "pdf"]);
        assert_eq!(
            merge_provider(&baseline.value, &v1, Version::V1, EntryOwnership::Proven).err(),
            Some(Code::OpencodeUnsupported)
        );
    }

    #[test]
    fn open_code_limit_and_fragment_input_are_compared_field_by_field() {
        fn limit_json(context: u64, input: Option<u64>, output: u64) -> Value {
            let mut limit = Map::new();
            limit.insert("context".into(), json!(context));
            if let Some(input) = input {
                limit.insert("input".into(), json!(input));
            }
            limit.insert("output".into(), json!(output));
            Value::Object(limit)
        }
        let fragment = |context, input, output| json!({"models": {"build": {"limit": limit_json(context, input, output)}}});
        let live = |open: Value, legacy: Option<(u64, u64)>| {
            let mut endpoint = json!({"id": "build", "open_code_limit": open});
            if let Some((context, output)) = legacy {
                endpoint["context_limit"] = json!(context);
                endpoint["output_limit"] = json!(output);
            }
            json!({"endpoints": [endpoint]})
        };
        for (fragment_input, live_input) in [(None, None), (Some(800), Some(800))] {
            assert_eq!(
                route_limits(&fragment(1000, fragment_input, 100)).unwrap(),
                endpoint_limits(&live(limit_json(1000, live_input, 100), None)).unwrap()
            );
        }
        for (fragment_input, live_input) in
            [(None, Some(800)), (Some(800), None), (Some(800), Some(700))]
        {
            assert_ne!(
                route_limits(&fragment(1000, fragment_input, 100)).unwrap(),
                endpoint_limits(&live(limit_json(1000, live_input, 100), None)).unwrap()
            );
        }
        // The nested declaration is the live view even beside stale legacy
        // fields; a missing nested declaration falls back to those fields,
        // which cannot attest the optional input limit.
        assert_eq!(
            route_limits(&fragment(1000, Some(800), 100)).unwrap(),
            endpoint_limits(&live(limit_json(1000, Some(800), 100), Some((1, 2)))).unwrap()
        );
        let legacy = |context: u64, output: u64| json!({"endpoints": [{"id": "build", "context_limit": context, "output_limit": output}]});
        assert_eq!(
            route_limits(&fragment(1000, None, 100)).unwrap(),
            endpoint_limits(&legacy(1000, 100)).unwrap()
        );
        assert_ne!(
            route_limits(&fragment(1000, Some(800), 100)).unwrap(),
            endpoint_limits(&legacy(1000, 100)).unwrap()
        );
        // Malformed live values are refused instead of falling back or
        // truncating, including values outside the JavaScript safe range.
        for invalid in [
            json!({"input": 800, "output": 100}),
            json!({"context": 0, "output": 100}),
            json!({"context": 1000, "output": 0}),
            json!({"context": 1000, "input": 0, "output": 100}),
            json!({"context": 1000, "input": 1001, "output": 100}),
            json!({"context": 1000, "input": 800.5, "output": 100}),
            json!({"context": 1000, "input": "800", "output": 100}),
            json!({"context": 1000, "input": 800}),
            json!({"context": 9007199254740992u64, "output": 100}),
        ] {
            assert_eq!(
                endpoint_limits(&live(invalid, Some((1, 2)))).err(),
                Some(Code::ConfigInvalid)
            );
        }
        assert_eq!(
            endpoint_limits(&legacy(9007199254740992, 100)).err(),
            Some(Code::ConfigInvalid)
        );
        let not_object = json!({"endpoints": [{"id": "build", "open_code_limit": true}]});
        assert_eq!(
            endpoint_limits(&not_object).err(),
            Some(Code::ConfigInvalid)
        );
        // The generated fragment uses the same strict shape and ordering rule.
        for invalid in [
            json!({"input": 800, "output": 100}),
            json!({"context": 0, "output": 100}),
            json!({"context": 1000, "input": 1001, "output": 100}),
            json!({"context": 1000, "output": 0}),
        ] {
            assert_eq!(
                route_limits(&json!({"models": {"build": {"limit": invalid}}})).err(),
                Some(Code::OpencodeUnsupported)
            );
        }
    }

    #[test]
    fn merge_writes_known_input_and_refuses_an_unattested_stale_input() {
        fn limit_json(context: u64, input: Option<u64>, output: u64) -> Value {
            let mut limit = Map::new();
            limit.insert("context".into(), json!(context));
            if let Some(input) = input {
                limit.insert("input".into(), json!(input));
            }
            limit.insert("output".into(), json!(output));
            Value::Object(limit)
        }
        let raw = br#"{
  "providers": {
    "sluice": {
      "package": "@opencode/ai/providers/openai-compatible/responses",
      "settings": {"baseURL": "http://127.0.0.1:1/v1", "apiKey": "old"},
      "models": {
        "build": {
          "name": "old",
          /* keep limit comment */
          "limit": {"context": 1, "input": 40000, "output": 2, "note": "KEEP"},
          "variants": {"high": {}},
          "unknown": "KEEP"
        }
      }
    }
  }
}"#;
        let fixture = Fixture::new("opencode.jsonc", raw);
        let baseline = fixture.baseline("1");
        let mut generated = provider();
        generated["models"]["build"]["limit"] = limit_json(2000, Some(1500), 100);
        let changes = merge_router_owned(&baseline.value, &generated).unwrap();
        let input = changes
            .iter()
            .find(|change| change.path.last().is_some_and(|key| key == "input"))
            .expect("input limit leaf");
        assert_eq!(input.path[3], "build");
        assert_eq!(input.before, Some(json!(40000)));
        assert_eq!(input.after, Some(json!(1500)));
        let fields: Vec<FieldChange> = changes
            .iter()
            .map(|change| FieldChange {
                path: change.path.clone(),
                value: change.after.clone(),
            })
            .collect();
        let next = document::apply(raw, Format::Jsonc, &fields).unwrap();
        let text = String::from_utf8(next.clone()).unwrap();
        assert!(text.contains("/* keep limit comment */"));
        let parsed = document::parse(&next, Format::Jsonc).unwrap().value;
        let build = &parsed["providers"]["sluice"]["models"]["build"];
        assert_eq!(build["limit"]["context"], json!(2000));
        assert_eq!(build["limit"]["input"], json!(1500));
        assert_eq!(build["limit"]["output"], json!(100));
        assert_eq!(build["limit"]["note"], "KEEP");
        assert_eq!(build["variants"], json!({"high": {}}));
        assert_eq!(build["unknown"], "KEEP");
        assert_eq!(build["name"], "build");

        // A fragment that no longer declares input cannot silently leave the
        // previous value in place.
        let mut stale = provider();
        stale["models"]["build"]["limit"] = limit_json(2000, None, 100);
        assert_eq!(
            merge_router_owned(&baseline.value, &stale).err(),
            Some(Code::OpencodeConflict)
        );

        // Adding input where the file had none is a normal undoable leaf.
        let raw = br#"{"providers":{"sluice":{"package":"@opencode/ai/providers/openai-compatible/responses","settings":{"baseURL":"http://127.0.0.1:1/v1","apiKey":"old"},"models":{"build":{"name":"old","limit":{"context":1,"output":2,"note":"KEEP"}}}}}}"#;
        let fixture = Fixture::new("opencode.json", raw);
        let baseline = fixture.baseline("1");
        let changes = merge_router_owned(&baseline.value, &generated).unwrap();
        let input = changes
            .iter()
            .find(|change| change.path.last().is_some_and(|key| key == "input"))
            .expect("input limit leaf");
        assert_eq!(input.before, None);
        assert_eq!(input.after, Some(json!(1500)));

        // A malformed generated input is refused instead of guessed.
        let mut invalid = generated.clone();
        invalid["models"]["build"]["limit"]["input"] = json!(2001);
        let fixture = Fixture::new("opencode.json", b"{}");
        let baseline = fixture.baseline("1");
        assert_eq!(
            merge_router(&baseline.value, &invalid).err(),
            Some(Code::OpencodeUnsupported)
        );
    }

    #[test]
    fn candidate_and_live_capabilities_must_match_for_both_versions() {
        let live = |images: bool| {
            json!({
                "endpoints": [{
                    "id": "build",
                    "capabilities": {
                        "tools": true,
                        "images": images,
                        "reasoning": true
                    }
                }]
            })
        };
        let mut v1_text = provider_v1();
        v1_text["models"]["build"]["modalities"]["input"] = json!(["text"]);
        let mut v2_text = provider();
        v2_text["models"]["build"]["capabilities"]["input"] = json!(["text"]);
        assert_eq!(
            check_capabilities(&provider_v1(), Version::V1, &live(true)),
            Ok(())
        );
        assert_eq!(
            check_capabilities(&v1_text, Version::V1, &live(false)),
            Ok(())
        );
        assert_eq!(
            check_capabilities(&provider_v1(), Version::V1, &live(false)).err(),
            Some(Code::ConfigInvalid)
        );
        assert_eq!(
            check_capabilities(&v1_text, Version::V1, &live(true)).err(),
            Some(Code::ConfigInvalid)
        );
        assert_eq!(
            check_capabilities(&provider(), Version::V2, &live(true)),
            Ok(())
        );
        assert_eq!(
            check_capabilities(&v2_text, Version::V2, &live(false)),
            Ok(())
        );
        assert_eq!(
            check_capabilities(&provider(), Version::V2, &live(false)).err(),
            Some(Code::ConfigInvalid)
        );
        assert_eq!(
            check_capabilities(&v2_text, Version::V2, &live(true)).err(),
            Some(Code::ConfigInvalid)
        );
        for key in ["tools", "images", "reasoning"] {
            let mut missing = live(true);
            missing["endpoints"][0]["capabilities"]
                .as_object_mut()
                .unwrap()
                .remove(key);
            assert_eq!(
                check_capabilities(&provider(), Version::V2, &missing).err(),
                Some(Code::ConfigInvalid),
                "missing live {key}"
            );
            assert_eq!(
                check_capabilities(&provider_v1(), Version::V1, &missing).err(),
                Some(Code::ConfigInvalid),
                "missing live {key}"
            );
        }
        let mut no_endpoints = live(true);
        no_endpoints.as_object_mut().unwrap().remove("endpoints");
        assert_eq!(
            check_capabilities(&provider(), Version::V2, &no_endpoints).err(),
            Some(Code::ConfigInvalid)
        );
    }

    #[test]
    fn shared_core_opencode_v2_fixture_parses_with_the_production_parser() {
        let path = Path::new(env!("CARGO_MANIFEST_DIR"))
            .join("../../../testdata/model-capabilities/opencode-v2-model.json");
        let raw = std::fs::read(&path).unwrap_or_else(|error| {
            panic!(
                "shared Core fixture {} must exist for this interop test: {error}",
                path.display()
            )
        });
        let value = document::parse(&raw, Format::Json).unwrap().value;
        let mut provider = provider();
        provider["models"] = json!({"build": value});
        let capabilities = candidate_capabilities(&provider, Version::V2).unwrap();
        assert!(!capabilities.is_empty());
        for projected in capabilities.values() {
            // The shared sample is text-only until Core advertises otherwise.
            assert!(!projected.images);
        }
        let fixture = Fixture::new("opencode.json", b"{}");
        let changes = merge_router(&fixture.baseline("1").value, &provider).unwrap();
        assert!(changes
            .iter()
            .any(|change| change.path.get(4).map(String::as_str) == Some("capabilities")));
        assert!(changes.iter().any(|change| {
            change.path
                == vec![
                    "providers".to_string(),
                    "sluice".to_string(),
                    "models".to_string(),
                    "build".to_string(),
                    "package".to_string(),
                ]
                && change.after == Some(json!("@opencode/ai/providers/openai-compatible"))
        }));
    }

    #[test]
    fn shared_core_opencode_v2_responses_fixture_keeps_route_protocol_and_agent_reference() {
        let path = Path::new(env!("CARGO_MANIFEST_DIR"))
            .join("../../../testdata/model-capabilities/opencode-v2-responses-model.json");
        let raw = std::fs::read(&path).unwrap_or_else(|error| {
            panic!(
                "shared Core fixture {} must exist for this interop test: {error}",
                path.display()
            )
        });
        let value = document::parse(&raw, Format::Json).unwrap().value;
        let mut provider = provider();
        provider["models"] = json!({"build": value});
        let fixture = Fixture::new(
            "opencode.json",
            br#"{"model":"sluice/build","agents":{"reviewer":{"mode":"subagent","model":"sluice/reviewer"}}}"#,
        );
        let baseline = fixture.baseline("1");
        let changes = merge_router(&baseline.value, &provider).unwrap();
        assert!(
            changes.iter().any(|change| {
                change.path
                    == vec![
                        "providers".to_string(),
                        "sluice".to_string(),
                        "models".to_string(),
                        "build".to_string(),
                        "package".to_string(),
                    ]
                    && change.after
                        == Some(json!("@opencode/ai/providers/openai-compatible/responses"))
            }),
            "{changes:?}"
        );
        let fields: Vec<FieldChange> = changes
            .iter()
            .map(|change| FieldChange {
                path: change.path.clone(),
                value: change.after.clone(),
            })
            .collect();
        let next = document::apply(
            baseline.raw.as_deref().unwrap_or_default(),
            Format::Json,
            &fields,
        )
        .unwrap();
        let parsed = document::parse(&next, Format::Json).unwrap().value;
        assert_eq!(parsed["model"], "sluice/build");
        assert_eq!(parsed["agents"]["reviewer"]["model"], "sluice/reviewer");
        assert_eq!(
            parsed["providers"]["sluice"]["models"]["build"]["package"],
            "@opencode/ai/providers/openai-compatible/responses"
        );
        let projected = projection(
            &Baseline {
                raw: Some(next),
                value: parsed,
                ..baseline
            },
            None,
        )
        .unwrap();
        assert_eq!(
            projected
                .route_protocols
                .iter()
                .map(|row| (row.route.as_str(), row.protocol))
                .collect::<Vec<_>>(),
            vec![("build", Some(RouteProtocol::Responses))]
        );
    }

    #[test]
    fn primary_only_and_mixed_versions() {
        let raw = br#"{
  "model": "openai/root",
  "agents": {
    "zeta": {"mode": "primary", "model": "openai/z"},
    "alpha": {"mode": "primary"},
    "beta": {"mode": "subagent", "model": "openai/b"},
    "build": {"model": "openai/build"},
    "plan": {"mode": "plan", "model": "openai/plan"},
    "all": {"mode": "all", "model": "openai/all"},
    "blocked": {"mode": "primary", "model": {"providerID": "openai", "model": "x", "unknown": true}}
  },
  "agent": {"legacy": {"model": "openai/legacy"}}
}
"#;
        let fixture = Fixture::new("opencode.json", raw);
        let projected = projection(&fixture.baseline("1"), None).unwrap();
        let editable: Vec<_> = projected
            .fields
            .iter()
            .filter(|field| field.editable)
            .map(|field| field_key(&field.field))
            .collect();
        assert_eq!(
            editable,
            vec![
                "root",
                "agent:all",
                "agent:alpha",
                "agent:beta",
                "agent:build",
                "agent:legacy",
                "agent:plan",
                "agent:zeta"
            ]
        );
        let build = projected
            .fields
            .iter()
            .find(|field| field_key(&field.field) == "agent:build")
            .unwrap();
        assert_eq!(build.scope, Some(AgentScope::Primary));
        let beta = projected
            .fields
            .iter()
            .find(|field| field_key(&field.field) == "agent:beta")
            .unwrap();
        assert_eq!(beta.scope, Some(AgentScope::Subagent));
        let alpha = projected
            .fields
            .iter()
            .find(|field| field_key(&field.field) == "agent:alpha")
            .unwrap();
        assert!(alpha.inherited);
        let legacy = projected
            .fields
            .iter()
            .find(|field| field_key(&field.field) == "agent:legacy")
            .unwrap();
        assert_eq!(legacy.value.as_deref(), Some("openai/legacy"));
        assert!(legacy.editable);
        let blocked = projected
            .fields
            .iter()
            .find(|field| field_key(&field.field) == "agent:blocked")
            .unwrap();
        assert!(!blocked.editable);
        assert_eq!(blocked.value, None);
    }

    #[test]
    fn projection_lists_core_routes_and_reads_declared_input_limits() {
        let raw = br#"{
  "model": "openai/big",
  "small_model": "openai/small",
  "providers": {
    "openai": {
      "models": {
        "big": {"limit": {"context": 420000, "output": 100000}},
        "small": {"limit": {"context": 500000, "input": 272000, "output": 100000}},
        "sol": {
          "limit": {"context": 420000, "output": 100000},
          "variants": [{"id": "xhigh-low", "settings": {}}]
        }
      }
    },
    "local-router": {"settings": {}, "models": {"explore": {"limit": {"context": 300000, "output": 100000}}}}
  }
}
"#;
        let fixture = Fixture::new("opencode.json", raw);
        let mut baseline = fixture.baseline("1");
        baseline.core_routes = Some(BTreeSet::from(["build".into(), "explore".into()]));
        let projected = projection(&baseline, None).unwrap();
        let limit = |key: &str| {
            projected
                .fields
                .iter()
                .find(|field| field_key(&field.field) == key)
                .unwrap()
                .input_limit
        };
        assert_eq!(limit("root"), Some(420000));
        assert_eq!(limit("small_model"), Some(272000));
        assert!(!projected
            .router_models
            .contains(&"local-router/build".to_string()));
        assert!(!projected
            .router_models
            .contains(&"model-router/build".to_string()));
        // Generated Core choices always use the canonical provider, while a
        // declared pre-rename reference stays readable.
        assert!(projected
            .router_models
            .contains(&"sluice/build".to_string()));
        assert!(projected
            .router_models
            .contains(&"sluice/explore".to_string()));
        assert!(projected
            .router_models
            .contains(&"local-router/explore".to_string()));
        assert_eq!(
            projected.router_declared,
            vec!["local-router/explore".to_string()]
        );
        assert!(projected
            .opencode_models
            .contains(&"openai/big".to_string()));
        assert!(projected
            .opencode_models
            .contains(&"openai/sol".to_string()));
        assert!(projected
            .opencode_models
            .contains(&"openai/sol#xhigh-low".to_string()));
    }

    #[test]
    fn auto_declared_route_extends_only_the_existing_router_entry() {
        let raw = br#"{
  // keep this comment
  "model": "openai/old",
  "agents": {"reviewer": {"mode": "subagent", "model": "openai/old"}},
  "providers": {
    "sluice": {
      "package": "@opencode/ai/providers/openai-compatible",
      "settings": {"baseURL": "http://127.0.0.1:19002/v1", "apiKey": "{file:/fixture/state/data-token}"},
      "headers": {"X-ModelRouter-Client": "opencode"},
      "models": {"explore": {"name": "explore", "limit": {"context": 1, "output": 1}, "capabilities": {"tools": false, "input": ["text"], "output": ["text"], "reasoning": {"supported": false}}}}
    },
    "other": {"apiKey": "{file:/private/SECRET}", "note": "KEEP"}
  },
  "unknownRoot": "KEEP"
}"#;
        let fixture = Fixture::new("opencode.jsonc", raw);
        let baseline = fixture.baseline("1");
        let directory = Directory::open(fixture.path.parent().unwrap())
            .unwrap()
            .identity()
            .unwrap();
        let entry = baseline.value["providers"]["sluice"].clone();
        let record = UndoRecord {
            version: 1,
            id: String::new(),
            state: JournalState::Prepared,
            target_path: baseline.target.path.clone(),
            directory_identity: directory,
            original_stamp: None,
            last_published_stamp: None,
            original_bytes: None,
            next_bytes: serde_json::to_vec(&json!({"providers": {"sluice": entry.clone()}}))
                .unwrap(),
            fields: vec![UndoField {
                path: vec!["providers".into(), "sluice".into()],
                before: None,
                after: Some(entry),
            }],
            owned_plugin: None,
        };
        undo::prepare_journal(&fixture.store, &record)
            .unwrap()
            .complete(baseline.stamp.as_ref().unwrap())
            .unwrap();
        let mut provider = provider();
        provider["models"]["new-route"] = json!({
            "name": "new-route",
            "limit": {"context": 200000, "input": 150000, "output": 100000},
            "capabilities": {
                "tools": true,
                "input": ["text", "image"],
                "output": ["text"],
                "reasoning": {"supported": true}
            }
        });
        let binding = RouteBinding {
            paths: fixture.store.core_paths().unwrap(),
            settings: baseline.settings.clone(),
            generation: json!([1, 1, "up", {}]),
            provider,
            routes: BTreeSet::from(["new-route".into()]),
        };
        let edits = vec![ModelEdit {
            field: ModelField::Agent {
                agent_id: "reviewer".into(),
            },
            value: Some("sluice/new-route".into()),
        }];
        let (plan, preview) = build_edit_plan(
            &baseline,
            "2".into(),
            "draft".into(),
            &edits,
            false,
            Some(&binding),
            EntryOwnership::Proven,
        )
        .unwrap();
        assert!(preview
            .lines
            .iter()
            .any(|line| line.contains("输入上限：未声明 → 150k")));
        let text = String::from_utf8(plan.next.clone()).unwrap();
        for kept in ["keep this comment", "KEEP", "SECRET", "\"explore\""] {
            assert!(text.contains(kept), "{kept}");
        }
        let saved = document::parse(&plan.next, Format::Jsonc).unwrap().value;
        assert_eq!(saved["agents"]["reviewer"]["model"], "sluice/new-route");
        assert!(saved["providers"]["sluice"]["models"]["new-route"].is_object());
        assert_eq!(
            saved["providers"]["sluice"]["models"]["new-route"]["limit"]["input"],
            150000
        );
        assert!(saved["providers"].get("model-router").is_none());
        assert_eq!(saved["providers"]["other"]["note"], "KEEP");
        publish_plan(&fixture.store, &plan).unwrap();
        let undo = undo_via_editor(
            &fixture.store,
            &fixture.target(),
            &undo::reconcile(
                &fixture.store,
                &baseline.target.path,
                &baseline.directory,
                baseline.raw.as_deref(),
                baseline.stamp.as_ref(),
            )
            .unwrap()
            .unwrap(),
        )
        .unwrap();
        assert_eq!(undo.0, raw);
    }

    #[test]
    fn append_declaration_never_rewrites_connection_settings() {
        let raw = br#"{
  "model": "openai/old",
  "agents": {"reviewer": {"mode": "subagent", "model": "openai/old"}},
  "providers": {
    "sluice": {
      "package": "@opencode/ai/providers/openai-compatible",
      "settings": {"baseURL": "http://127.0.0.1:19002/v1", "apiKey": "{file:/fixture/state/data-token}", "custom": "KEEP"},
      "headers": {"X-ModelRouter-Client": "opencode", "X-Custom": "KEEP"},
      "compatibility": {"requireFinishReason": false},
      "models": {"explore": {"name": "explore", "limit": {"context": 1, "output": 1}, "capabilities": {"tools": false, "input": ["text"], "output": ["text"], "reasoning": {"supported": false}}}}
    }
  }
}"#;
        let fixture = Fixture::new("opencode.json", raw);
        let baseline = fixture.baseline("1");
        let mut provider = provider();
        for route in ["first", "second"] {
            provider["models"][route] = json!({
                "name": route,
                "limit": {"context": 100000, "input": 50000, "output": 10000},
                "capabilities": {
                    "tools": true,
                    "input": ["text"],
                    "output": ["text"],
                    "reasoning": {"supported": true}
                }
            });
        }
        let binding = RouteBinding {
            paths: fixture.store.core_paths().unwrap(),
            settings: baseline.settings.clone(),
            generation: json!([1, 1, "up", {}]),
            provider,
            routes: BTreeSet::from(["first".into(), "second".into()]),
        };
        let edits = vec![ModelEdit {
            field: ModelField::Root,
            value: Some("sluice/first".into()),
        }];
        let (plan, _) = build_edit_plan(
            &baseline,
            "2".into(),
            "draft".into(),
            &edits,
            false,
            Some(&binding),
            EntryOwnership::Proven,
        )
        .unwrap();
        let parsed = document::parse(&plan.next, Format::Json).unwrap().value;
        let entry = &parsed["providers"]["sluice"];
        assert_eq!(entry["settings"]["baseURL"], "http://127.0.0.1:19002/v1");
        assert_eq!(
            entry["settings"]["apiKey"],
            "{file:/fixture/state/data-token}"
        );
        assert_eq!(entry["settings"]["custom"], "KEEP");
        assert_eq!(entry["headers"]["X-ModelRouter-Client"], "opencode");
        assert_eq!(entry["headers"]["X-Custom"], "KEEP");
        assert_eq!(entry["compatibility"]["requireFinishReason"], false);
        assert!(entry["models"]["first"].is_object());

        // Two new routes on the same provider are one preview and one merge.
        let edits = vec![
            ModelEdit {
                field: ModelField::Root,
                value: Some("sluice/first".into()),
            },
            ModelEdit {
                field: ModelField::Agent {
                    agent_id: "reviewer".into(),
                },
                value: Some("sluice/second".into()),
            },
        ];
        let fixture = Fixture::new("opencode.json", raw);
        let baseline = fixture.baseline("1");
        let (plan, preview) = build_edit_plan(
            &baseline,
            "3".into(),
            "draft".into(),
            &edits,
            false,
            Some(&binding),
            EntryOwnership::Proven,
        )
        .unwrap();
        let parsed = document::parse(&plan.next, Format::Json).unwrap().value;
        assert!(parsed["providers"]["sluice"]["models"]["first"].is_object());
        assert!(parsed["providers"]["sluice"]["models"]["second"].is_object());
        assert!(preview.lines.iter().any(|line| line.contains("sluice")));

        // A different endpoint/key is a clear conflict: the editor refuses to
        // touch existing connection settings.
        let conflict = String::from_utf8_lossy(raw)
            .replace("http://127.0.0.1:19002/v1", "http://127.0.0.1:1/v1");
        let fixture = Fixture::new("opencode.json", conflict.as_bytes());
        let baseline = fixture.baseline("1");
        assert_eq!(
            build_edit_plan(
                &baseline,
                "4".into(),
                "draft".into(),
                &edits,
                false,
                Some(&binding),
                EntryOwnership::Proven,
            )
            .err(),
            Some(Code::OpencodeConflict)
        );
    }

    #[test]
    fn pure_v1_file_creates_a_v1_router_entry_and_v1_variant_fields() {
        let raw = br#"{
  "model": "openai/old",
  "agent": {"reviewer": {"model": "openai/old"}}
}"#;
        let fixture = Fixture::new("opencode.json", raw);
        let mut baseline = fixture.baseline("1");
        baseline.core_routes = Some(BTreeSet::from(["build".into()]));
        let mut binding_provider = provider();
        binding_provider["models"]["build"] = json!({
            "name": "build",
            "limit": {"context": 200000, "input": 150000, "output": 100000},
            "capabilities": {
                "tools": true,
                "input": ["text"],
                "output": ["text"],
                "reasoning": {"supported": true}
            }
        });
        let binding = RouteBinding {
            paths: fixture.store.core_paths().unwrap(),
            settings: baseline.settings.clone(),
            generation: json!([1, 1, "up", {}]),
            provider: binding_provider,
            routes: BTreeSet::from(["build".into()]),
        };
        let edits = vec![
            ModelEdit {
                field: ModelField::Root,
                value: Some("sluice/build".into()),
            },
            ModelEdit {
                field: ModelField::Agent {
                    agent_id: "reviewer".into(),
                },
                value: Some("openai/new#low".into()),
            },
        ];
        let (plan, _) = build_edit_plan(
            &baseline,
            "2".into(),
            "draft".into(),
            &edits,
            false,
            Some(&binding),
            EntryOwnership::Absent,
        )
        .unwrap();
        let parsed = document::parse(&plan.next, Format::Json).unwrap().value;
        assert!(parsed.get("providers").is_none());
        assert_eq!(parsed["provider"]["sluice"]["npm"], V1_PACKAGE);
        assert_eq!(
            parsed["provider"]["sluice"]["models"]["build"]["tool_call"],
            true
        );
        assert_eq!(parsed["agent"]["reviewer"]["model"], "openai/new");
        assert_eq!(parsed["agent"]["reviewer"]["variant"], "low");

        publish_plan(&fixture.store, &plan).unwrap();
        let baseline = fixture.baseline("3");
        let mut binding = binding;
        binding.provider["models"]["second"] = binding.provider["models"]["build"].clone();
        binding.routes.insert("second".into());
        let edits = [ModelEdit {
            field: ModelField::Root,
            value: Some("sluice/second".into()),
        }];
        let ownership = entry_ownership(
            &fixture.store,
            &baseline,
            edit_provider_version(&baseline.value, false),
        )
        .unwrap();
        let (plan, _) = build_edit_plan(
            &baseline,
            "4".into(),
            "draft".into(),
            &edits,
            false,
            Some(&binding),
            ownership,
        )
        .unwrap();
        publish_plan(&fixture.store, &plan).unwrap();
        let saved = fixture.baseline("5").value;
        assert!(saved.get("providers").is_none());
        assert_eq!(saved["model"], "sluice/second");
        let models = &saved["provider"]["sluice"]["models"];
        assert_eq!(models["build"]["tool_call"], true);
        assert_eq!(models["second"]["tool_call"], true);
        assert_eq!(models["second"]["limit"]["input"], 150000);

        // V2 keeps the inline reference form.
        let raw_v2 = br#"{"agents": {"reviewer": {"mode": "subagent", "model": "openai/old"}}}"#;
        let fixture = Fixture::new("opencode.json", raw_v2);
        let baseline = fixture.baseline("1");
        let edits = vec![ModelEdit {
            field: ModelField::Agent {
                agent_id: "reviewer".into(),
            },
            value: Some("openai/new#low".into()),
        }];
        let (plan, _) = build_edit_plan(
            &baseline,
            "3".into(),
            "draft".into(),
            &edits,
            false,
            None,
            EntryOwnership::Absent,
        )
        .unwrap();
        let parsed = document::parse(&plan.next, Format::Json).unwrap().value;
        assert_eq!(parsed["agents"]["reviewer"]["model"], "openai/new#low");
        assert!(parsed["agents"]["reviewer"].get("variant").is_none());
    }

    #[test]
    fn router_policy_is_evaluated_per_actual_provider_id() {
        let raw = br#"{
  "providers": {
    "local-router": {
      "package": "@opencode/ai/providers/openai-compatible",
      "settings": {"baseURL": "http://127.0.0.1:19002/v1", "apiKey": "{file:/fixture/state/data-token}"},
      "headers": {"X-ModelRouter-Client": "opencode"},
      "models": {"legacy": {"name": "legacy", "limit": {"context": 1, "output": 1}, "capabilities": {"tools": true, "input": ["text"], "output": ["text"], "reasoning": {"supported": true}}}}
    },
    "sluice": {
      "package": "@opencode/ai/providers/openai-compatible/responses",
      "settings": {"baseURL": "http://127.0.0.1:19002/v1", "apiKey": "{file:/fixture/state/data-token}"},
      "headers": {"X-ModelRouter-Client": "opencode"},
      "models": {"build": {"name": "build", "limit": {"context": 1, "output": 1}, "capabilities": {"tools": true, "input": ["text"], "output": ["text"], "reasoning": {"supported": true}}}}
    }
  },
  "disabled_providers": ["local-router"]
}"#;
        let fixture = Fixture::new("opencode.json", raw);
        let baseline = fixture.baseline("1");
        let projected = projection(&baseline, None).unwrap();
        assert!(projected
            .router_disabled
            .contains(&"local-router".to_string()));
        assert!(projected
            .router_models
            .contains(&"sluice/build".to_string()));
        assert!(!projected
            .router_models
            .contains(&"local-router/legacy".to_string()));

        let legacy = vec![ModelEdit {
            field: ModelField::Root,
            value: Some("local-router/legacy".into()),
        }];
        assert_eq!(
            route_needed(&baseline, &legacy, false).err(),
            Some(Code::OpencodeConflict)
        );
        assert_eq!(
            build_edit_plan(
                &baseline,
                "2".into(),
                "draft".into(),
                &legacy,
                false,
                None,
                EntryOwnership::Absent,
            )
            .err(),
            Some(Code::OpencodeConflict)
        );
        let canonical = vec![ModelEdit {
            field: ModelField::Root,
            value: Some("sluice/build".into()),
        }];
        assert_eq!(route_needed(&baseline, &canonical, false), Ok(false));
        assert!(build_edit_plan(
            &baseline,
            "3".into(),
            "draft".into(),
            &canonical,
            false,
            None,
            EntryOwnership::Absent,
        )
        .is_ok());

        // The reverse allowlist enables only the legacy id. The old entry stays
        // readable for an already declared reference, but the canonical writer
        // is disabled.
        let raw = String::from_utf8_lossy(raw).replace(
            r#""disabled_providers": ["local-router"]"#,
            r#""enabled_providers": ["local-router"]"#,
        );
        let fixture = Fixture::new("opencode.json", raw.as_bytes());
        let baseline = fixture.baseline("1");
        let projected = projection(&baseline, None).unwrap();
        assert!(projected.router_disabled.contains(&"sluice".to_string()));
        assert_eq!(
            route_needed(&baseline, &canonical, false).err(),
            Some(Code::OpencodeConflict)
        );
        assert_eq!(route_needed(&baseline, &legacy, false), Ok(false));
    }

    #[test]
    fn small_model_and_v1_agents_are_editable_in_their_own_map() {
        let raw = br#"{
  "small_model": "openai/mini",
  "agent": {
    "reviewer": {"model": "openai/old", "variant": "high"},
    "other": {"mode": "subagent"}
  }
}"#;
        let fixture = Fixture::new("opencode.json", raw);
        let baseline = fixture.baseline("1");
        let projected = projection(&baseline, None).unwrap();
        let small = projected
            .fields
            .iter()
            .find(|field| field_key(&field.field) == "small_model")
            .unwrap();
        assert!(small.editable);
        assert_eq!(small.value.as_deref(), Some("openai/mini"));
        let reviewer = projected
            .fields
            .iter()
            .find(|field| field_key(&field.field) == "agent:reviewer")
            .unwrap();
        assert_eq!(reviewer.value.as_deref(), Some("openai/old#high"));
        assert_eq!(reviewer.scope, Some(AgentScope::Primary));
        let other = projected
            .fields
            .iter()
            .find(|field| field_key(&field.field) == "agent:other")
            .unwrap();
        assert!(other.inherited);
        assert_eq!(other.scope, Some(AgentScope::Subagent));
        assert!(other.editable);

        let edits = vec![
            ModelEdit {
                field: ModelField::SmallModel,
                value: Some("openai/super-mini".into()),
            },
            ModelEdit {
                field: ModelField::Agent {
                    agent_id: "reviewer".into(),
                },
                value: Some("openai/new#low".into()),
            },
            ModelEdit {
                field: ModelField::Agent {
                    agent_id: "other".into(),
                },
                value: Some("openai/sub".into()),
            },
        ];
        let (plan, preview) = build_edit_plan(
            &baseline,
            "2".into(),
            "draft".into(),
            &edits,
            false,
            None,
            EntryOwnership::Proven,
        )
        .unwrap();
        let saved = document::parse(&plan.next, Format::Json).unwrap().value;
        assert_eq!(saved["small_model"], "openai/super-mini");
        assert_eq!(saved["agent"]["reviewer"]["model"], "openai/new");
        assert_eq!(saved["agent"]["reviewer"]["variant"], "low");
        assert_eq!(saved["agent"]["other"]["model"], "openai/sub");
        assert!(saved.get("agents").is_none());
        let text = preview.lines.join("\n");
        assert!(text.contains("根级小模型"));
        assert!(text.contains("Agent reviewer 模型"));
        assert!(text.contains("Agent other 模型"));
    }

    #[test]
    fn nested_file_agent_ids_project_and_edit_inside_their_original_map() {
        let raw = br#"{"agents": {"team/reviewer": {"mode": "subagent", "model": "openai/old"}}}"#;
        let fixture = Fixture::new("opencode.json", raw);
        let baseline = fixture.baseline("1");
        let projected = projection(&baseline, None).unwrap();
        let nested = projected
            .fields
            .iter()
            .find(|field| field_key(&field.field) == "agent:team/reviewer")
            .unwrap();
        assert!(nested.editable);
        assert_eq!(nested.scope, Some(AgentScope::Subagent));
        let edits = vec![ModelEdit {
            field: ModelField::Agent {
                agent_id: "team/reviewer".into(),
            },
            value: Some("openai/new".into()),
        }];
        let (plan, _) = build_edit_plan(
            &baseline,
            "2".into(),
            "draft".into(),
            &edits,
            false,
            None,
            EntryOwnership::Proven,
        )
        .unwrap();
        let saved = document::parse(&plan.next, Format::Json).unwrap().value;
        assert_eq!(saved["agents"]["team/reviewer"]["model"], "openai/new");
    }

    #[test]
    fn preview_cannot_authorize_new_fields() {
        for request in [
            r#"{"generation":"1","baseline_id":"1","draft_revision":"1","intent":{"kind":"edit","edits":[],"sync_router":false},"secret":"SENTINEL"}"#,
            r#"{"generation":"1","baseline_id":"1","draft_revision":"1","intent":{"kind":"edit","edits":[],"sync_router":false,"path":["model"]}}"#,
            r#"{"generation":"1","baseline_id":"1","draft_revision":"1","intent":{"kind":"edit","edits":[{"field":{"kind":"root","path":["model"]},"value":null}],"sync_router":false}}"#,
            r#"{"generation":"1","baseline_id":"1","draft_revision":"1","intent":{"kind":"edit","edits":[{"field":{"kind":"root"},"value":{"raw":"SENTINEL"}}],"sync_router":false}}"#,
        ] {
            assert!(serde_json::from_str::<ConfigPreviewRequest>(request).is_err());
        }
        let fixture = Fixture::new("opencode.json", br#"{"model":"openai/old"}"#);
        let baseline = fixture.baseline("1");
        assert_eq!(
            build_edit_plan(
                &baseline,
                "2".into(),
                "1".into(),
                &[],
                false,
                None,
                EntryOwnership::Proven
            )
            .err(),
            Some(Code::OpencodeUnsupported)
        );
        let duplicate = vec![
            ModelEdit {
                field: ModelField::Root,
                value: Some("openai/a".into()),
            },
            ModelEdit {
                field: ModelField::Root,
                value: Some("openai/b".into()),
            },
        ];
        assert_eq!(
            build_edit_plan(
                &baseline,
                "2".into(),
                "1".into(),
                &duplicate,
                false,
                None,
                EntryOwnership::Proven
            )
            .err(),
            Some(Code::ConfigInvalid)
        );
    }

    #[test]
    fn router_merge_conflicts_and_no_prune() {
        let raw = br#"{"providers":{"sluice":{"package":"old","settings":false}}}"#;
        let fixture = Fixture::new("opencode.json", raw);
        let baseline = fixture.baseline("1");
        assert_eq!(
            merge_router(&baseline.value, &provider()).err(),
            Some(Code::OpencodeConflict)
        );
        let raw = br#"{"providers":{"sluice":{"settings":{},"headers":{"X-ModelRouter-Client":"opencode","x-modelrouter-client":"opencode"},"models":{"keep":{"name":"KEEP"}}}}}"#;
        let fixture = Fixture::new("opencode.json", raw);
        let baseline = fixture.baseline("1");
        assert_eq!(
            merge_router(&baseline.value, &provider()).err(),
            Some(Code::OpencodeConflict)
        );
        let raw = br#"{"providers":{"sluice":{"settings":{},"models":{"keep":{"name":"KEEP"}}}}}"#;
        let fixture = Fixture::new("opencode.json", raw);
        let baseline = fixture.baseline("1");
        let changes = merge_router_owned(&baseline.value, &provider()).unwrap();
        assert!(!changes
            .iter()
            .any(|change| change.path.get(3).is_some_and(|route| route == "keep")));
    }

    #[test]
    fn native_offline_and_route_generation() {
        let fixture = Fixture::new(
            "opencode.jsonc",
            b"{\n  // keep\n  \"model\": \"openai/old\"\n}\n",
        );
        std::fs::set_permissions(&fixture.path, std::fs::Permissions::from_mode(0o640)).unwrap();
        let baseline = fixture.baseline("1");
        let edits = vec![ModelEdit {
            field: ModelField::Root,
            value: Some("openai/new".into()),
        }];
        let (plan, preview) = build_edit_plan(
            &baseline,
            "2".into(),
            "draft-1".into(),
            &edits,
            false,
            None,
            EntryOwnership::Proven,
        )
        .unwrap();
        assert!(plan.route.is_none());
        assert!(preview.lines.iter().any(|line| line.contains("根模型")));
        assert!(preview.lines.join("\n").contains("openai/new"));
        publish_plan(&fixture.store, &plan).unwrap();
        let text = std::fs::read_to_string(&fixture.path).unwrap();
        assert!(text.contains("// keep"));
        assert_eq!(
            std::fs::metadata(&fixture.path).unwrap().mode() & 0o777,
            0o640
        );
        let parsed = document::parse(text.as_bytes(), Format::Jsonc)
            .unwrap()
            .value;
        assert_eq!(parsed["model"], "openai/new");
        let backup = std::fs::read_dir(fixture.path.parent().unwrap())
            .unwrap()
            .map(|entry| entry.unwrap().path())
            .find(|path| path.extension().is_some_and(|extension| extension == "bak"))
            .unwrap();
        assert_eq!(std::fs::metadata(&backup).unwrap().mode() & 0o777, 0o600);
        let journal_dir = fixture.store.app_config_dir().join("opencode-undo");
        assert_eq!(
            std::fs::metadata(&journal_dir).unwrap().mode() & 0o777,
            0o700
        );
        let journal = std::fs::read_dir(&journal_dir)
            .unwrap()
            .map(|entry| entry.unwrap().path())
            .find(|path| {
                path.extension()
                    .is_some_and(|extension| extension == "json")
            })
            .unwrap();
        assert_eq!(std::fs::metadata(&journal).unwrap().mode() & 0o777, 0o600);
        let saved: Value = serde_json::from_slice(&std::fs::read(&journal).unwrap()).unwrap();
        assert_eq!(saved["state"], "completed");
        assert_eq!(
            saved["last_published_stamp"]["ino"].as_u64(),
            Some(std::fs::metadata(&fixture.path).unwrap().ino())
        );
        assert_ne!(
            saved["last_published_stamp"]["ino"].as_u64(),
            saved["original_stamp"]["ino"].as_u64()
        );
    }

    #[test]
    fn route_provenance_drift_refusal() {
        let fixture = Fixture::new(
            "opencode.json",
            br#"{"model":"openai/old","providers":{"sluice":{"settings":{},"models":{"build":{}}}}}"#,
        );
        let baseline = fixture.baseline("1");
        let binding = RouteBinding {
            paths: fixture.store.core_paths().unwrap(),
            settings: baseline.settings.clone(),
            generation: json!([1, 1, "up", {}]),
            provider: provider(),
            routes: BTreeSet::from(["build".into()]),
        };
        let edits = vec![ModelEdit {
            field: ModelField::Root,
            value: Some("sluice/build".into()),
        }];
        let (plan, _) = build_edit_plan(
            &baseline,
            "2".into(),
            "draft".into(),
            &edits,
            true,
            Some(&binding),
            EntryOwnership::Proven,
        )
        .unwrap();
        let mut changed = binding.clone();
        changed.generation = json!([2, 1, "up", {}]);
        assert_eq!(
            check_route(plan.route.as_ref().unwrap(), &changed),
            Err(Code::OpencodeConflict)
        );
        let mut changed_provider = binding.clone();
        changed_provider.provider["models"]["build"]["limit"]["context"] = json!(1);
        assert_eq!(
            check_route(plan.route.as_ref().unwrap(), &changed_provider),
            Err(Code::OpencodeConflict)
        );
        let mut changed_capability = binding.clone();
        changed_capability.provider["models"]["build"]["capabilities"]["input"] = json!(["text"]);
        assert_eq!(
            check_route(plan.route.as_ref().unwrap(), &changed_capability),
            Err(Code::OpencodeConflict)
        );
        // The optional input limit belongs to the same preview/write fence:
        // neither a newly declared value nor a changed value may ride on an
        // unchanged generation.
        let mut added_input = binding.clone();
        added_input.provider["models"]["build"]["limit"]["input"] = json!(150000);
        assert_eq!(
            check_route(plan.route.as_ref().unwrap(), &added_input),
            Err(Code::OpencodeConflict)
        );
        let mut input_binding = binding.clone();
        input_binding.provider["models"]["build"]["limit"]["input"] = json!(150000);
        let (input_plan, _) = build_edit_plan(
            &baseline,
            "5".into(),
            "draft".into(),
            &edits,
            true,
            Some(&input_binding),
            EntryOwnership::Proven,
        )
        .unwrap();
        let parsed = document::parse(&input_plan.next, Format::Json)
            .unwrap()
            .value;
        assert_eq!(
            parsed["providers"]["sluice"]["models"]["build"]["limit"]["input"],
            json!(150000)
        );
        let mut changed_input = input_binding.clone();
        changed_input.provider["models"]["build"]["limit"]["input"] = json!(149999);
        assert_eq!(
            check_route(input_plan.route.as_ref().unwrap(), &changed_input),
            Err(Code::OpencodeConflict)
        );
        let missing = vec![ModelEdit {
            field: ModelField::Root,
            value: Some("sluice/missing".into()),
        }];
        assert_eq!(
            build_edit_plan(
                &baseline,
                "3".into(),
                "draft".into(),
                &missing,
                false,
                Some(&binding),
                EntryOwnership::Proven,
            )
            .err(),
            Some(Code::OpencodeConflict)
        );
        let declared_fixture = Fixture::new(
            "opencode.json",
            br#"{"providers":{"sluice":{"settings":{},"models":{"build":{}}}}}"#,
        );
        let declared = declared_fixture.baseline("1");
        let (declared_plan, _) = build_edit_plan(
            &declared,
            "4".into(),
            "draft".into(),
            &edits,
            false,
            Some(&binding),
            EntryOwnership::Proven,
        )
        .unwrap();
        let parsed = document::parse(&declared_plan.next, Format::Json)
            .unwrap()
            .value;
        assert_eq!(parsed["model"], "sluice/build");
    }

    #[test]
    fn route_validation_rejects_disk_candidate_not_served_by_live_snapshot() {
        let fixture = Fixture::new("opencode.json", b"{}");
        let paths = fixture.store.core_paths().unwrap();
        let api_key = format!("{{file:{}/data-token}}", paths.state.display());
        let capabilities = |images: bool| {
            json!({
                "tools": true,
                "input": if images { json!(["text", "image"]) } else { json!(["text"]) },
                "output": ["text"],
                "reasoning": {"supported": true}
            })
        };
        let fragment = |routes: &[(&str, u64, u64, bool)]| {
            let models: serde_json::Map<_, _> = routes
                .iter()
                .map(|(id, context, output, images)| {
                    (
                        (*id).to_owned(),
                        json!({
                            "name": id,
                            "limit": {"context": context, "output": output},
                            "capabilities": capabilities(*images)
                        }),
                    )
                })
                .collect();
            serde_json::to_string(&json!({
                "providers": {
                    "sluice": {
                        "package": "@opencode/ai/providers/openai-compatible/responses",
                        "name": "ModelRouter",
                        "settings": {
                            "baseURL": "http://127.0.0.1:19002/v1",
                            "apiKey": api_key.as_str()
                        },
                        "headers": {"X-ModelRouter-Client": "opencode"},
                        "models": models
                    }
                }
            }))
            .unwrap()
        };
        let snapshot = |routes: &[(&str, i64, i64, bool)]| {
            json!({
                "settings": {"data_addr": "127.0.0.1:19002"},
                "endpoints": routes
                    .iter()
                    .map(|(id, context, output, images)| json!({
                        "id": id,
                        "context_limit": context,
                        "output_limit": output,
                        "capabilities": {
                            "tools": true,
                            "images": images,
                            "reasoning": true
                        }
                    }))
                    .collect::<Vec<_>>()
            })
        };
        let live_a = snapshot(&[("a", 100, 10, true)]);
        let matched =
            parse_route_provider(&fragment(&[("a", 100, 10, true)]), &paths, &live_a).unwrap();
        assert_eq!(
            route_routes(&matched).unwrap(),
            BTreeSet::from(["a".into()])
        );
        assert_eq!(
            parse_route_provider(
                &fragment(&[("a", 100, 10, true), ("b", 200, 20, true)]),
                &paths,
                &live_a
            )
            .err(),
            Some(Code::ConfigInvalid)
        );
        for changed in [(99, 10, true), (100, 9, true)] {
            assert_eq!(
                parse_route_provider(
                    &fragment(&[("a", changed.0, changed.1, changed.2)]),
                    &paths,
                    &live_a
                )
                .err(),
                Some(Code::ConfigInvalid)
            );
        }
        // A text-only candidate and an image-capable candidate are different
        // claims even when the numeric limits and generation are unchanged.
        assert_eq!(
            parse_route_provider(&fragment(&[("a", 100, 10, false)]), &paths, &live_a).err(),
            Some(Code::ConfigInvalid)
        );
        let text_only_live = snapshot(&[("a", 100, 10, false)]);
        assert!(
            parse_route_provider(&fragment(&[("a", 100, 10, false)]), &paths, &text_only_live)
                .is_ok()
        );
        assert_eq!(
            parse_route_provider(&fragment(&[("a", 100, 10, true)]), &paths, &text_only_live).err(),
            Some(Code::ConfigInvalid)
        );
        // The live endpoint capability view is required; it is never inferred
        // from the unchanged generation, limits, or a previous snapshot.
        let mut missing = live_a.clone();
        missing["endpoints"][0]
            .as_object_mut()
            .unwrap()
            .remove("capabilities");
        assert_eq!(
            parse_route_provider(&fragment(&[("a", 100, 10, true)]), &paths, &missing).err(),
            Some(Code::ConfigInvalid)
        );
        for key in ["tools", "images", "reasoning"] {
            let mut partial = live_a.clone();
            partial["endpoints"][0]["capabilities"]
                .as_object_mut()
                .unwrap()
                .remove(key);
            assert_eq!(
                parse_route_provider(&fragment(&[("a", 100, 10, true)]), &paths, &partial).err(),
                Some(Code::ConfigInvalid),
                "missing live {key}"
            );
        }
        let mut unknown_media = fragment(&[("a", 100, 10, true)]);
        unknown_media = unknown_media.replace(
            r#""input":["text","image"]"#,
            r#""input":["text","image","audio"]"#,
        );
        assert_eq!(
            parse_route_provider(&unknown_media, &paths, &live_a).err(),
            Some(Code::OpencodeUnsupported)
        );
        let mut image_output = fragment(&[("a", 100, 10, true)]);
        image_output = image_output.replace(r#""output":["text"]"#, r#""output":["text","image"]"#);
        assert_eq!(
            parse_route_provider(&image_output, &paths, &live_a).err(),
            Some(Code::OpencodeUnsupported)
        );
        let after_await = snapshot(&[("a", 101, 10, true)]);
        assert_eq!(
            parse_route_provider(&fragment(&[("a", 100, 10, true)]), &paths, &after_await).err(),
            Some(Code::ConfigInvalid)
        );
        let capability_changed = snapshot(&[("a", 100, 10, false)]);
        assert_eq!(
            parse_route_provider(
                &fragment(&[("a", 100, 10, true)]),
                &paths,
                &capability_changed
            )
            .err(),
            Some(Code::ConfigInvalid)
        );
        // The optional nested OpenCode limit is part of the same before/after
        // comparison. A legacy-only snapshot cannot attest the input value.
        let mut open_live = live_a.clone();
        open_live["endpoints"][0]["open_code_limit"] =
            json!({"context": 100, "input": 80, "output": 10});
        let mut input_fragment = fragment(&[("a", 100, 10, true)]);
        input_fragment = input_fragment.replace(
            r#""limit":{"context":100,"output":10}"#,
            r#""limit":{"context":100,"input":80,"output":10}"#,
        );
        assert!(parse_route_provider(&input_fragment, &paths, &open_live).is_ok());
        assert_eq!(
            parse_route_provider(&input_fragment, &paths, &live_a).err(),
            Some(Code::ConfigInvalid)
        );
        assert_eq!(
            parse_route_provider(&fragment(&[("a", 100, 10, true)]), &paths, &open_live).err(),
            Some(Code::ConfigInvalid)
        );
        let mut input_after_await = open_live.clone();
        input_after_await["endpoints"][0]["open_code_limit"]["input"] = json!(79);
        assert_eq!(
            parse_route_provider(&input_fragment, &paths, &input_after_await).err(),
            Some(Code::ConfigInvalid)
        );
    }

    fn record(_fixture: &Fixture, baseline: &Baseline, next: Vec<u8>) -> UndoRecord {
        UndoRecord {
            version: 1,
            id: String::new(),
            state: JournalState::Prepared,
            target_path: baseline.target.path.clone(),
            directory_identity: baseline.directory,
            original_stamp: baseline
                .stamp
                .as_ref()
                .map(undo::StoredStamp::from_stamp)
                .transpose()
                .unwrap(),
            last_published_stamp: None,
            original_bytes: baseline.raw.clone(),
            next_bytes: next,
            fields: vec![UndoField {
                path: vec!["model".into()],
                before: baseline.value.get("model").cloned(),
                after: Some(json!("openai/new")),
            }],
            owned_plugin: None,
        }
    }

    fn completed_record(fixture: &Fixture, baseline: &Baseline, next: Vec<u8>) -> UndoRecord {
        let mut record = record(fixture, baseline, next);
        record.id = "9".into();
        record.state = JournalState::Completed;
        record.last_published_stamp = record.original_stamp.clone();
        record
    }

    #[test]
    fn prepared_fsync_failure_is_zero_publish_and_reconciles() {
        for point in [
            undo::PREPARE_BEFORE_WRITE,
            undo::PREPARE_AFTER_WRITE,
            undo::PREPARE_AFTER_FILE_SYNC,
            undo::PREPARE_AFTER_DIR_SYNC,
        ] {
            let fixture = Fixture::new("opencode.json", br#"{"model":"openai/old"}"#);
            let baseline = fixture.baseline("1");
            let edits = vec![ModelEdit {
                field: ModelField::Root,
                value: Some("openai/new".into()),
            }];
            let (plan, _) = build_edit_plan(
                &baseline,
                "2".into(),
                "draft".into(),
                &edits,
                false,
                None,
                EntryOwnership::Proven,
            )
            .unwrap();
            undo::arm_fault(point);
            assert_eq!(
                publish_plan(&fixture.store, &plan),
                Err(Code::OpencodeRecoveryRequired)
            );
            assert_eq!(
                std::fs::read(&fixture.path).unwrap(),
                br#"{"model":"openai/old"}"#
            );
        }

        let fixture = Fixture::new("opencode.json", br#"{"model":"openai/old"}"#);
        let baseline = fixture.baseline("1");
        let edits = vec![ModelEdit {
            field: ModelField::Root,
            value: Some("openai/new".into()),
        }];
        let (plan, _) = build_edit_plan(
            &baseline,
            "2".into(),
            "draft".into(),
            &edits,
            false,
            None,
            EntryOwnership::Proven,
        )
        .unwrap();
        undo::arm_fault("complete_before_rename");
        assert_eq!(
            publish_plan(&fixture.store, &plan),
            Err(Code::OpencodeRecoveryRequired)
        );
        assert_eq!(
            serde_json::from_slice::<Value>(&std::fs::read(&fixture.path).unwrap()).unwrap()
                ["model"],
            "openai/new"
        );
        let current = read_target(&fixture.path).unwrap();
        let id = undo::reconcile(
            &fixture.store,
            &baseline.target.path,
            &baseline.directory,
            current.raw.as_deref(),
            current.stamp.as_ref(),
        )
        .unwrap()
        .unwrap();
        let record = undo::load_completed(
            &fixture.store,
            &baseline.target.path,
            &baseline.directory,
            &id,
        )
        .unwrap();
        assert_eq!(record.state, JournalState::Completed);
    }

    #[test]
    fn undo_after_rename_and_crash() {
        let fixture = Fixture::new("opencode.json", br#"{"model":"openai/old"}"#);
        let baseline = fixture.baseline("1");
        let next = br#"{"model":"openai/new"}"#.to_vec();
        let id = undo::prepare_journal(&fixture.store, &record(&fixture, &baseline, next.clone()))
            .unwrap()
            .id()
            .to_owned();
        let current = read_target(&fixture.path).unwrap();
        assert_eq!(
            undo::reconcile(
                &fixture.store,
                &baseline.target.path,
                &baseline.directory,
                current.raw.as_deref(),
                current.stamp.as_ref(),
            ),
            Ok(None)
        );
        let journal = std::fs::read(
            fixture
                .store
                .app_config_dir()
                .join("opencode-undo")
                .join(format!("{id}.json")),
        )
        .unwrap();
        assert_eq!(
            serde_json::from_slice::<Value>(&journal).unwrap()["state"],
            "reconciled"
        );

        let fixture = Fixture::new("opencode.json", br#"{"model":"openai/old"}"#);
        let baseline = fixture.baseline("1");
        let next = br#"{"model":"openai/new"}"#.to_vec();
        let id = undo::prepare_journal(&fixture.store, &record(&fixture, &baseline, next.clone()))
            .unwrap()
            .id()
            .to_owned();
        std::fs::write(&fixture.path, &next).unwrap();
        let current = read_target(&fixture.path).unwrap();
        assert_eq!(
            undo::reconcile(
                &fixture.store,
                &baseline.target.path,
                &baseline.directory,
                current.raw.as_deref(),
                current.stamp.as_ref(),
            ),
            Ok(Some(id.clone()))
        );
        let completed = undo::load_completed(
            &fixture.store,
            &baseline.target.path,
            &baseline.directory,
            &id,
        )
        .unwrap();
        assert_eq!(
            completed.last_published_stamp.unwrap().ino,
            std::fs::metadata(&fixture.path).unwrap().ino()
        );

        let fixture = Fixture::new("opencode.json", br#"{"model":"openai/old"}"#);
        let baseline = fixture.baseline("1");
        let id = undo::prepare_journal(
            &fixture.store,
            &record(&fixture, &baseline, br#"{"model":"openai/new"}"#.to_vec()),
        )
        .unwrap()
        .id()
        .to_owned();
        std::fs::write(&fixture.path, br#"{"model":"openai/other"}"#).unwrap();
        let current = read_target(&fixture.path).unwrap();
        assert_eq!(
            undo::reconcile(
                &fixture.store,
                &baseline.target.path,
                &baseline.directory,
                current.raw.as_deref(),
                current.stamp.as_ref(),
            ),
            Err(Code::OpencodeRecoveryRequired)
        );
        let journal = std::fs::read(
            fixture
                .store
                .app_config_dir()
                .join("opencode-undo")
                .join(format!("{id}.json")),
        )
        .unwrap();
        assert_eq!(
            serde_json::from_slice::<Value>(&journal).unwrap()["state"],
            "prepared"
        );
    }

    #[test]
    fn undo_absence_and_user_changes() {
        let fixture = Fixture::new(
            "opencode.jsonc",
            b"{\n  // keep file comment\n  \"agents\": {\n    \"alpha\": {\"mode\": \"primary\"}\n  }\n}\n",
        );
        let baseline = fixture.baseline("1");
        let edits = vec![ModelEdit {
            field: ModelField::Agent {
                agent_id: "alpha".into(),
            },
            value: Some("openai/new".into()),
        }];
        let (plan, _) = build_edit_plan(
            &baseline,
            "2".into(),
            "draft".into(),
            &edits,
            false,
            None,
            EntryOwnership::Proven,
        )
        .unwrap();
        publish_plan(&fixture.store, &plan).unwrap();
        let after = read_target(&fixture.path).unwrap();
        let value = document::parse(after.raw.as_ref().unwrap(), Format::Jsonc)
            .unwrap()
            .value;
        let unrelated = vec![FieldChange {
            path: vec!["agents".into(), "alpha".into(), "note".into()],
            value: Some(json!("KEEP")),
        }];
        let with_note =
            document::apply(after.raw.as_ref().unwrap(), Format::Jsonc, &unrelated).unwrap();
        std::fs::write(&fixture.path, &with_note).unwrap();
        let baseline = fixture.baseline("3");
        let id = undo::reconcile(
            &fixture.store,
            &baseline.target.path,
            &baseline.directory,
            baseline.raw.as_deref(),
            baseline.stamp.as_ref(),
        )
        .unwrap()
        .unwrap();
        let record = undo::load_completed(
            &fixture.store,
            &baseline.target.path,
            &baseline.directory,
            &id,
        )
        .unwrap();
        assert_eq!(record.fields[0].before, None);
        let (undo_plan, preview) =
            build_undo_plan(&baseline, "4".into(), "draft".into(), &record).unwrap();
        assert!(preview.lines.join("\n").contains("删除"));
        let parsed = document::parse(&undo_plan.next, Format::Jsonc)
            .unwrap()
            .value;
        assert!(parsed["agents"]["alpha"].get("model").is_none());
        assert_eq!(parsed["agents"]["alpha"]["note"], "KEEP");
        assert_eq!(parsed["agents"]["alpha"]["mode"], "primary");
        assert!(String::from_utf8(undo_plan.next)
            .unwrap()
            .contains("keep file comment"));
        assert_eq!(value["agents"]["alpha"]["model"], "openai/new");
    }

    #[test]
    fn undo_transaction_is_all_or_nothing_and_prunes_only_empty_original_containers() {
        let fixture = Fixture::new(
            "opencode.json",
            br#"{"agents":{"alpha":{"mode":"primary","model":"openai/new"}}}"#,
        );
        let baseline = fixture.baseline("1");
        let record = UndoRecord {
            version: 1,
            id: "9".into(),
            state: JournalState::Completed,
            target_path: baseline.target.path.clone(),
            directory_identity: baseline.directory,
            original_stamp: baseline
                .stamp
                .as_ref()
                .map(undo::StoredStamp::from_stamp)
                .transpose()
                .unwrap(),
            last_published_stamp: baseline
                .stamp
                .as_ref()
                .map(undo::StoredStamp::from_stamp)
                .transpose()
                .unwrap(),
            original_bytes: baseline.raw.clone(),
            next_bytes: baseline.raw.clone().unwrap(),
            fields: vec![
                UndoField {
                    path: vec!["agents".into(), "alpha".into(), "model".into()],
                    before: None,
                    after: Some(json!("openai/new")),
                },
                UndoField {
                    path: vec!["model".into()],
                    before: None,
                    after: Some(json!("openai/other")),
                },
            ],
            owned_plugin: None,
        };
        assert_eq!(
            undo::undo_changes(&record, &baseline.value, Format::Jsonc).unwrap_err(),
            Code::OpencodeConflict
        );
        let record = UndoRecord {
            fields: vec![UndoField {
                path: vec!["agents".into(), "alpha".into(), "model".into()],
                before: None,
                after: Some(json!("openai/new")),
            }],
            ..record
        };
        assert!(undo::undo_changes(&record, &baseline.value, Format::Jsonc).is_ok());
        let prune = undo::prune_changes(
            &record,
            &json!({}),
            br#"{"agents":{"alpha":{}}}"#,
            Format::Json,
        )
        .unwrap();
        assert_eq!(
            prune[0].path,
            vec!["agents".to_string(), "alpha".to_string()]
        );
        assert!(undo::prune_changes(
            &record,
            &json!({}),
            br#"{"agents":{"alpha":{ /* keep */ }}}"#,
            Format::Jsonc
        )
        .unwrap()
        .is_empty());
    }

    #[test]
    fn round_trip_edit_write_readback_undo() {
        const V1: &str = r#""agent": {"legacy": {"model": "openai/v1-keep"}}"#;
        const SUBAGENT: &str = r#""beta": {"mode": "subagent", "model": "openai/subagent-keep"}"#;
        const OTHER_AGENT: &str =
            r#""gamma": {"mode": "primary", "model": "openai/other-agent-keep"}"#;
        const PROVIDER: &str = r#""providers": {
    "other": {"options": {"apiKey": "{env:PRIVATE_SENTINEL}"}, "note": "PRIVATE_SENTINEL"}
  }"#;
        const DEFAULT_RAW: &[u8] = br#"{"model":"openai/default-keep","agents":{"other":{"mode":"primary","model":"openai/default-agent"}}}"#;
        let original = br#"{
  // round-trip keep comment
  "$schema": "https://opencode.ai/config.json",
  "model": "openai/root-old",
  "agent": {"legacy": {"model": "openai/v1-keep"}},
  "agents": {
    "alpha": {"mode": "primary", "model": "openai/alpha-old"},
    "beta": {"mode": "subagent", "model": "openai/subagent-keep"},
    "gamma": {"mode": "primary", "model": "openai/other-agent-keep"}
  },
  "providers": {
    "other": {"options": {"apiKey": "{env:PRIVATE_SENTINEL}"}, "note": "PRIVATE_SENTINEL"}
  },
  "unknownRoot": {"keep": "PRIVATE_SENTINEL"}
}
"#;
        let fixture = Fixture::new("opencode.JsOnC", original);
        let default_path = fixture.path.with_file_name("opencode.json");
        std::fs::write(&default_path, DEFAULT_RAW).unwrap();
        let baseline = fixture.baseline("1");
        assert_eq!(baseline.format, Format::Jsonc);
        assert_eq!(baseline.target.path, fixture.path);

        let edits = vec![
            ModelEdit {
                field: ModelField::Root,
                value: Some("openai/root-new".into()),
            },
            ModelEdit {
                field: ModelField::Agent {
                    agent_id: "alpha".into(),
                },
                value: Some("openai/alpha-new".into()),
            },
        ];
        let (plan, preview) = build_edit_plan(
            &baseline,
            "2".into(),
            "draft".into(),
            &edits,
            false,
            None,
            EntryOwnership::Proven,
        )
        .unwrap();
        assert_eq!(preview.target.path, fixture.path);
        let preview_text = serde_json::to_string(&preview).unwrap();
        assert!(preview_text.contains("根模型"));
        assert!(preview_text.contains("Agent alpha 模型"));
        assert!(!preview_text.contains("PRIVATE_SENTINEL"));
        publish_plan(&fixture.store, &plan).unwrap();
        assert_eq!(std::fs::read(&default_path).unwrap(), DEFAULT_RAW);

        let saved_raw = std::fs::read(&fixture.path).unwrap();
        let saved_text = std::str::from_utf8(&saved_raw).unwrap();
        for kept in [V1, SUBAGENT, OTHER_AGENT, PROVIDER] {
            assert!(saved_text.contains(kept), "{kept}");
        }
        assert!(saved_text.contains("// round-trip keep comment"));
        let saved_value = document::parse(&saved_raw, Format::Jsonc).unwrap().value;
        assert_eq!(saved_value["model"], "openai/root-new");
        assert_eq!(saved_value["agents"]["alpha"]["model"], "openai/alpha-new");
        assert_eq!(saved_value["agents"]["alpha"]["mode"], "primary");
        assert_eq!(
            saved_value["agents"]["beta"]["model"],
            "openai/subagent-keep"
        );
        assert_eq!(
            saved_value["agents"]["gamma"]["model"],
            "openai/other-agent-keep"
        );
        assert_eq!(saved_value["agent"]["legacy"]["model"], "openai/v1-keep");
        assert_eq!(
            saved_value["providers"]["other"]["note"],
            "PRIVATE_SENTINEL"
        );

        let state_dir = fixture.path.parent().unwrap();
        let backups: Vec<_> = std::fs::read_dir(state_dir)
            .unwrap()
            .map(|entry| entry.unwrap().path())
            .filter(|path| path.extension().is_some_and(|extension| extension == "bak"))
            .collect();
        assert_eq!(backups.len(), 1);
        let backup_name = backups[0].file_name().unwrap().to_str().unwrap();
        assert!(backup_name.starts_with("opencode.JsOnC.modelrouter-"));
        assert!(backup_name.ends_with(".bak"));
        assert_eq!(
            std::fs::metadata(&backups[0]).unwrap().mode() & 0o777,
            0o600
        );
        assert_eq!(std::fs::read(&backups[0]).unwrap(), original);

        let journal_dir = fixture.store.app_config_dir().join("opencode-undo");
        assert_eq!(
            std::fs::metadata(&journal_dir).unwrap().mode() & 0o777,
            0o700
        );
        let journal = std::fs::read_dir(&journal_dir)
            .unwrap()
            .map(|entry| entry.unwrap().path())
            .find(|path| {
                path.extension()
                    .is_some_and(|extension| extension == "json")
            })
            .unwrap();
        assert_eq!(std::fs::metadata(&journal).unwrap().mode() & 0o777, 0o600);
        let record: UndoRecord = serde_json::from_slice(&std::fs::read(&journal).unwrap()).unwrap();
        assert_eq!(record.state, JournalState::Completed);
        assert_eq!(record.target_path, fixture.path);
        assert_eq!(record.original_bytes.as_deref(), Some(original.as_slice()));
        assert_eq!(record.next_bytes, saved_raw);
        assert_eq!(
            record
                .fields
                .iter()
                .map(|field| field.path.join("."))
                .collect::<Vec<_>>(),
            ["model", "agents.alpha.model"]
        );

        let unrelated = vec![FieldChange {
            path: vec!["agents".into(), "alpha".into(), "note".into()],
            value: Some(json!("KEEP_NOTE")),
        }];
        let with_note = document::apply(&saved_raw, Format::Jsonc, &unrelated).unwrap();
        std::fs::write(&fixture.path, &with_note).unwrap();
        let saved = fixture.baseline("3");
        let id = undo::reconcile(
            &fixture.store,
            &saved.target.path,
            &saved.directory,
            saved.raw.as_deref(),
            saved.stamp.as_ref(),
        )
        .unwrap()
        .unwrap();
        let record =
            undo::load_completed(&fixture.store, &saved.target.path, &saved.directory, &id)
                .unwrap();
        let (undo_plan, undo_preview) =
            build_undo_plan(&saved, "4".into(), "draft".into(), &record).unwrap();
        assert_eq!(undo_preview.target.path, fixture.path);
        let undo_preview_text = serde_json::to_string(&undo_preview).unwrap();
        assert!(undo_preview_text.contains("根模型"));
        assert!(undo_preview_text.contains("Agent alpha 模型"));
        assert!(!undo_preview_text.contains("PRIVATE_SENTINEL"));
        publish_plan(&fixture.store, &undo_plan).unwrap();
        assert_eq!(std::fs::read(&default_path).unwrap(), DEFAULT_RAW);

        let restored_raw = std::fs::read(&fixture.path).unwrap();
        let restored_text = std::str::from_utf8(&restored_raw).unwrap();
        for kept in [V1, SUBAGENT, OTHER_AGENT, PROVIDER] {
            assert!(restored_text.contains(kept), "{kept}");
        }
        assert!(restored_text.contains("// round-trip keep comment"));
        assert!(restored_text.contains("KEEP_NOTE"));
        let parsed = document::parse(&restored_raw, Format::Jsonc).unwrap().value;
        assert_eq!(parsed["model"], "openai/root-old");
        assert_eq!(parsed["agents"]["alpha"]["model"], "openai/alpha-old");
        assert_eq!(parsed["agents"]["alpha"]["note"], "KEEP_NOTE");
        assert_eq!(parsed["agents"]["alpha"]["mode"], "primary");
        assert_eq!(parsed["agents"]["beta"]["model"], "openai/subagent-keep");
        assert_eq!(
            parsed["agents"]["gamma"]["model"],
            "openai/other-agent-keep"
        );
        assert_eq!(parsed["agent"]["legacy"]["model"], "openai/v1-keep");
        assert_eq!(parsed["providers"]["other"]["note"], "PRIVATE_SENTINEL");
        assert_eq!(
            std::fs::read_dir(state_dir)
                .unwrap()
                .map(|entry| entry.unwrap().path())
                .filter(|path| path.extension().is_some_and(|extension| extension == "bak"))
                .filter(|path| !path
                    .file_name()
                    .unwrap()
                    .to_str()
                    .unwrap()
                    .starts_with("opencode.JsOnC.modelrouter-"))
                .count(),
            0
        );
    }

    #[test]
    fn journal_creates_private_app_config_directory() {
        let fixture = Fixture::new("opencode.json", br#"{"model":"openai/old"}"#);
        std::fs::remove_dir_all(fixture.store.app_config_dir()).unwrap();
        let baseline = fixture.baseline("1");
        let edits = vec![ModelEdit {
            field: ModelField::Root,
            value: Some("openai/new".into()),
        }];
        let (plan, _) = build_edit_plan(
            &baseline,
            "2".into(),
            "draft".into(),
            &edits,
            false,
            None,
            EntryOwnership::Proven,
        )
        .unwrap();
        publish_plan(&fixture.store, &plan).unwrap();
        assert_eq!(
            std::fs::metadata(fixture.store.app_config_dir())
                .unwrap()
                .mode()
                & 0o777,
            0o700
        );
        assert!(fixture
            .store
            .app_config_dir()
            .join("opencode-undo")
            .exists());
    }

    #[test]
    fn nofollow_permissions_acl_and_directory_replacement() {
        let fixture = Fixture::new("opencode.json", br#"{"model":"openai/old"}"#);
        let baseline = fixture.baseline("1");
        let undo_record = record(&fixture, &baseline, br#"{"model":"openai/new"}"#.to_vec());
        let prepared = undo::prepare_journal(&fixture.store, &undo_record).unwrap();
        let id = prepared.id().to_owned();
        let journal_dir = fixture.store.app_config_dir().join("opencode-undo");
        let journal = journal_dir.join(format!("{id}.json"));
        let current = read_target(&fixture.path).unwrap();
        std::fs::set_permissions(&journal, std::fs::Permissions::from_mode(0o644)).unwrap();
        assert_eq!(
            undo::reconcile(
                &fixture.store,
                &baseline.target.path,
                &baseline.directory,
                current.raw.as_deref(),
                current.stamp.as_ref(),
            ),
            Err(Code::OpencodeRecoveryRequired)
        );
        std::fs::set_permissions(&journal, std::fs::Permissions::from_mode(0o600)).unwrap();
        std::fs::set_permissions(&journal_dir, std::fs::Permissions::from_mode(0o755)).unwrap();
        assert_eq!(
            undo::reconcile(
                &fixture.store,
                &baseline.target.path,
                &baseline.directory,
                current.raw.as_deref(),
                current.stamp.as_ref(),
            ),
            Err(Code::OpencodeRecoveryRequired)
        );

        let fixture = Fixture::new("opencode.json", br#"{"model":"openai/old"}"#);
        let root = fixture.root.path().join("config/opencode-undo");
        std::fs::create_dir_all(&root).unwrap();
        std::fs::set_permissions(&root, std::fs::Permissions::from_mode(0o700)).unwrap();
        let link = root.join("1.json");
        std::os::unix::fs::symlink(fixture.root.path().join("target"), &link).unwrap();
        assert_eq!(
            undo::reconcile(
                &fixture.store,
                Path::new("/fixture/opencode.json"),
                &DirectoryIdentity { dev: 1, ino: 1 },
                None,
                None,
            ),
            Err(Code::OpencodeRecoveryRequired)
        );

        let fixture = Fixture::new("opencode.json", br#"{"model":"openai/old"}"#);
        let baseline = fixture.baseline("1");
        let prepared = undo::prepare_journal(
            &fixture.store,
            &record(&fixture, &baseline, br#"{"model":"openai/new"}"#.to_vec()),
        )
        .unwrap();
        let id = prepared.id().to_owned();
        let journal_dir = fixture.store.app_config_dir().join("opencode-undo");
        let moved = fixture.store.app_config_dir().join("opencode-undo-moved");
        std::fs::rename(&journal_dir, &moved).unwrap();
        std::fs::create_dir(&journal_dir).unwrap();
        std::fs::set_permissions(&journal_dir, std::fs::Permissions::from_mode(0o700)).unwrap();
        let stamp = read_target(&fixture.path).unwrap().stamp.unwrap();
        assert_eq!(prepared.complete(&stamp), Ok(()));
        let saved: Value =
            serde_json::from_slice(&std::fs::read(moved.join(format!("{id}.json"))).unwrap())
                .unwrap();
        assert_eq!(saved["state"], "completed");
        assert!(!journal_dir.join(format!("{id}.json")).exists());

        let fixture = Fixture::new("opencode.json", br#"{"model":"openai/old"}"#);
        let link_file = fixture.root.path().join("state/link.json");
        std::os::unix::fs::symlink(&fixture.path, &link_file).unwrap();
        let target = Target {
            path: link_file,
            is_default: false,
            chosen: true,
            missing: false,
            generation: "1".into(),
        };
        assert_eq!(
            read_baseline(&fixture.store, target, "1".into()).err(),
            Some(Code::ConfigUnreadable)
        );

        let fixture = Fixture::new("opencode.json", br#"{"model":"openai/old"}"#);
        #[cfg(target_os = "macos")]
        {
            let status = std::process::Command::new("/bin/chmod")
                .arg("+a")
                .arg("everyone allow read")
                .arg(&fixture.path)
                .status()
                .unwrap();
            assert!(status.success());
            assert_eq!(
                read_baseline(&fixture.store, fixture.target(), "1".into()).err(),
                Some(Code::OpencodeUnsupported)
            );
        }

        let fixture = Fixture::new("opencode.json", br#"{"model":"openai/old"}"#);
        let baseline = fixture.baseline("1");
        let state = fixture.root.path().join("state");
        let moved = fixture.root.path().join("state-moved");
        std::fs::rename(&state, &moved).unwrap();
        std::fs::create_dir(&state).unwrap();
        std::fs::write(state.join("opencode.json"), br#"{"model":"openai/old"}"#).unwrap();
        let current = read_target(&fixture.path).unwrap();
        assert_ne!(current.directory, baseline.directory);
        assert!(!same_current(&baseline, &current));
        let edits = vec![ModelEdit {
            field: ModelField::Root,
            value: Some("openai/new".into()),
        }];
        let (plan, _) = build_edit_plan(
            &baseline,
            "2".into(),
            "draft".into(),
            &edits,
            false,
            None,
            EntryOwnership::Proven,
        )
        .unwrap();
        assert_eq!(
            publish_plan(&fixture.store, &plan),
            Err(Code::OpencodeConflict)
        );
        assert_eq!(
            std::fs::read(fixture.path.with_file_name("opencode.json")).unwrap(),
            br#"{"model":"openai/old"}"#
        );
    }

    #[test]
    fn command_registration_and_acl_match() {
        let manifest = Path::new(env!("CARGO_MANIFEST_DIR"));
        let build = std::fs::read_to_string(manifest.join("build.rs")).unwrap();
        let main = std::fs::read_to_string(manifest.join("src/main.rs")).unwrap();
        let capability = std::fs::read_to_string(manifest.join("capabilities/main.json")).unwrap();
        for command in [
            "opencode_config_read",
            "opencode_config_peek",
            "opencode_config_preview",
            "opencode_config_write",
            "opencode_quota_read",
            "opencode_quota_disarm",
            "opencode_quota_remember",
            "opencode_quota_switch",
        ] {
            assert!(build.matches(command).count() >= 2, "{command}");
            assert!(main.matches(command).count() >= 2, "{command}");
            let permission = std::fs::read_to_string(
                manifest.join(format!("permissions/autogenerated/{command}.toml")),
            )
            .unwrap();
            assert!(permission.contains(&format!("allow-{}", command.replace('_', "-"))));
            assert!(permission.contains(command));
            assert!(capability.contains(&format!("allow-{}", command.replace('_', "-"))));
        }
        for forbidden in ["fs:", "shell:", "dialog:"] {
            assert!(!capability.contains(forbidden));
        }
    }

    #[test]
    fn route_protocol_peek_can_read_a_remembered_target_during_a_settings_operation() {
        let raw = serde_json::to_vec(&json!({"providers": {"sluice": provider()}})).unwrap();
        let fixture = Fixture::new("chosen.json", &raw);
        fixture
            .store
            .set_opencode_target_path(&fixture.path)
            .unwrap();
        let plans = Plans::default();
        let _operation = fixture.store.reserve().unwrap();

        let protocols = peek_route_protocols(&fixture.store, &plans).unwrap();
        assert_eq!(
            serde_json::to_value(&protocols).unwrap(),
            json!([{"route": "build", "protocol": "responses"}]),
        );
        let state = plans.0.lock().unwrap();
        assert!(!state.editor_restored);
        assert!(state.editor.baseline.is_none());
    }

    #[test]
    fn route_protocol_peek_retries_a_target_cached_as_missing() {
        let fixture = Fixture::new("chosen.jsonc", b"");
        fixture
            .store
            .set_opencode_target_path(&fixture.path)
            .unwrap();
        let plans = Plans::default();
        let target = plans
            .0
            .lock()
            .unwrap()
            .target_for_editor(&fixture.store)
            .unwrap();
        assert!(target.missing);
        assert_eq!(
            peek_route_protocols(&fixture.store, &plans).unwrap_err(),
            Code::OpencodeTargetMissing
        );

        let raw = json!({"providers": {"sluice": provider()}});
        std::fs::write(&fixture.path, format!("// restored\n{raw}")).unwrap();
        let protocols = peek_route_protocols(&fixture.store, &plans).unwrap();
        assert_eq!(
            serde_json::to_value(&protocols).unwrap(),
            json!([{"route": "build", "protocol": "responses"}]),
        );
        assert!(plans.0.lock().unwrap().missing);
    }

    #[test]
    fn route_protocol_peek_does_not_read_an_unchosen_default() {
        let fixture = Fixture::new("chosen.json", b"");
        let default = super::super::default_target_path(&fixture.store).unwrap();
        std::fs::create_dir_all(default.parent().unwrap()).unwrap();
        std::fs::write(default, b"{}").unwrap();
        assert_eq!(
            peek_route_protocols(&fixture.store, &Plans::default()).unwrap_err(),
            Code::OpencodeSelectionRequired,
        );
    }

    #[test]
    fn safe_error_never_contains_input() {
        let error = document::parse(b"{\"PRIVATE_SENTINEL\":", Format::Json).unwrap_err();
        assert_eq!(error, Code::ConfigInvalid);
        assert!(!format!("{error:?}").contains("PRIVATE_SENTINEL"));
        assert_eq!(
            serde_json::to_string(&Code::OpencodeRecoveryRequired).unwrap(),
            "\"opencode_recovery_required\""
        );
        assert_eq!(
            serde_json::to_string(&Code::OpencodeConflict).unwrap(),
            "\"opencode_conflict\""
        );
        assert_eq!(
            serde_json::to_string(&Code::OpencodeUnsupported).unwrap(),
            "\"opencode_unsupported\""
        );
        assert_eq!(
            serde_json::to_string(&Code::OpencodeTargetMissing).unwrap(),
            "\"opencode_target_missing\""
        );
    }

    #[test]
    fn rust_wire_fixture_matches_typescript_shape() {
        let target = Target {
            path: PathBuf::from("/fixture/opencode.JSONC"),
            is_default: false,
            chosen: true,
            missing: false,
            generation: "2".into(),
        };
        let projection = ConfigProjection {
            target: target.clone(),
            baseline_id: "1".into(),
            exists: true,
            fields: vec![
                ModelProjection {
                    field: ModelField::Root,
                    value: Some("openai/gpt-5".into()),
                    editable: true,
                    inherited: false,
                    scope: None,
                    input_limit: Some(400000),
                    reason: None,
                },
                ModelProjection {
                    field: ModelField::Agent {
                        agent_id: "coder".into(),
                    },
                    value: Some("local-router/build#high".into()),
                    editable: true,
                    inherited: false,
                    scope: Some(AgentScope::Primary),
                    input_limit: Some(200000),
                    reason: None,
                },
            ],
            opencode_models: vec!["openai/gpt-5".into()],
            router_models: vec!["local-router/build".into()],
            router_declared: vec!["local-router/build".into()],
            router_disabled: vec![],
            route_protocols: vec![],
            router_ready: true,
            warnings: vec!["文件保存不等于 OpenCode 已加载".into()],
            undo_id: Some("9".into()),
        };
        let expected_projection = json!({
            "target": {"path": "/fixture/opencode.JSONC", "is_default": false, "chosen": true, "missing": false, "generation": "2"},
            "baseline_id": "1",
            "exists": true,
            "fields": [
                {"field": {"kind": "root"}, "value": "openai/gpt-5", "editable": true, "inherited": false, "scope": null, "input_limit": 400000, "reason": null},
                {"field": {"kind": "agent", "agent_id": "coder"}, "value": "local-router/build#high", "editable": true, "inherited": false, "scope": "primary", "input_limit": 200000, "reason": null}
            ],
            "opencode_models": ["openai/gpt-5"],
            "router_models": ["local-router/build"],
            "router_declared": ["local-router/build"],
            "router_disabled": [],
            "route_protocols": [],
            "router_ready": true,
            "warnings": ["文件保存不等于 OpenCode 已加载"],
            "undo_id": "9"
        });
        assert_eq!(
            serde_json::to_value(projection.clone()).unwrap(),
            expected_projection
        );
        assert_eq!(
            serde_json::to_value(ConfigPreview {
                target,
                baseline_id: "1".into(),
                draft_revision: "draft-1".into(),
                plan_id: "2".into(),
                lines: vec![
                    "- 根模型：旧值不显示".into(),
                    "+ 根模型：openai/gpt-5".into(),
                ],
                warnings: vec!["运行时选模未验证".into()],
            })
            .unwrap(),
            json!({
                "target": {"path": "/fixture/opencode.JSONC", "is_default": false, "chosen": true, "missing": false, "generation": "2"},
                "baseline_id": "1",
                "draft_revision": "draft-1",
                "plan_id": "2",
                "lines": ["- 根模型：旧值不显示", "+ 根模型：openai/gpt-5"],
                "warnings": ["运行时选模未验证"]
            })
        );
        let result = serde_json::to_value(ConfigWriteResult {
            projection,
            status: WriteStatus::Saved,
        })
        .unwrap();
        assert_eq!(result["status"], "saved");
        assert_eq!(result["projection"], expected_projection);
    }

    #[cfg(target_os = "macos")]
    fn add_inheritable_acl(path: &Path) {
        let status = std::process::Command::new("/bin/chmod")
            .arg("+a")
            .arg("everyone allow read,file_inherit,directory_inherit")
            .arg(path)
            .status()
            .unwrap();
        assert!(status.success());
    }

    #[cfg(target_os = "macos")]
    #[test]
    fn inherited_acl_blocks_private_writes_before_target_bytes() {
        let original = br#"{"model":"openai/old"}"#;
        let fixture = Fixture::new("opencode.json", original);
        let baseline = fixture.baseline("1");
        let edits = vec![ModelEdit {
            field: ModelField::Root,
            value: Some("openai/new".into()),
        }];
        let (plan, _) = build_edit_plan(
            &baseline,
            "2".into(),
            "draft".into(),
            &edits,
            false,
            None,
            EntryOwnership::Proven,
        )
        .unwrap();
        let state = fixture.path.parent().unwrap();
        add_inheritable_acl(state);
        let probe = state.join("acl-probe");
        std::fs::write(&probe, b"probe").unwrap();
        assert_eq!(
            reject_acl(&std::fs::File::open(&probe).unwrap()),
            Err(Code::OpencodeUnsupported)
        );
        assert_eq!(
            publish_plan(&fixture.store, &plan),
            Err(Code::OpencodeUnsupported)
        );
        assert_eq!(std::fs::read(&fixture.path).unwrap(), original);
        assert!(!std::fs::read_dir(state).unwrap().any(|entry| {
            entry
                .unwrap()
                .path()
                .extension()
                .is_some_and(|extension| extension == "bak")
        }));

        let fixture = Fixture::new("opencode.json", original);
        let baseline = fixture.baseline("1");
        let (plan, _) = build_edit_plan(
            &baseline,
            "2".into(),
            "draft".into(),
            &edits,
            false,
            None,
            EntryOwnership::Proven,
        )
        .unwrap();
        add_inheritable_acl(fixture.store.app_config_dir());
        assert_eq!(
            publish_plan(&fixture.store, &plan),
            Err(Code::OpencodeUnsupported)
        );
        assert_eq!(std::fs::read(&fixture.path).unwrap(), original);
        assert!(!std::fs::read_dir(fixture.path.parent().unwrap())
            .unwrap()
            .any(|entry| {
                entry
                    .unwrap()
                    .path()
                    .extension()
                    .is_some_and(|extension| extension == "bak")
            }));
    }

    #[test]
    fn post_publish_mutation_requires_recovery_and_keeps_prepared_evidence() {
        let original = br#"{"model":"openai/old"}"#;
        let fixture = Fixture::new("opencode.json", original);
        let baseline = fixture.baseline("1");
        let edits = vec![ModelEdit {
            field: ModelField::Root,
            value: Some("openai/new".into()),
        }];
        let (plan, _) = build_edit_plan(
            &baseline,
            "2".into(),
            "draft".into(),
            &edits,
            false,
            None,
            EntryOwnership::Proven,
        )
        .unwrap();
        let mutated = br#"{"model":"openai/mutated"}"#.to_vec();
        arm_after_publish_mutation(mutated.clone());
        assert_eq!(
            publish_plan(&fixture.store, &plan),
            Err(Code::OpencodeRecoveryRequired)
        );
        assert_eq!(std::fs::read(&fixture.path).unwrap(), mutated);

        let backup = std::fs::read_dir(fixture.path.parent().unwrap())
            .unwrap()
            .map(|entry| entry.unwrap().path())
            .find(|path| path.extension().is_some_and(|extension| extension == "bak"))
            .expect("backup");
        assert_eq!(std::fs::read(backup).unwrap(), original);

        let journal_dir = fixture.store.app_config_dir().join("opencode-undo");
        let journals: Vec<_> = std::fs::read_dir(&journal_dir)
            .unwrap()
            .map(|entry| entry.unwrap().path())
            .filter(|path| {
                path.extension()
                    .is_some_and(|extension| extension == "json")
            })
            .collect();
        assert_eq!(journals.len(), 1);
        let saved: Value = serde_json::from_slice(&std::fs::read(&journals[0]).unwrap()).unwrap();
        assert_eq!(saved["state"], "prepared");

        let current = read_target(&fixture.path).unwrap();
        assert_eq!(
            undo::reconcile(
                &fixture.store,
                &baseline.target.path,
                &baseline.directory,
                current.raw.as_deref(),
                current.stamp.as_ref(),
            ),
            Err(Code::OpencodeRecoveryRequired)
        );
        let saved: Value = serde_json::from_slice(&std::fs::read(&journals[0]).unwrap()).unwrap();
        assert_eq!(saved["state"], "prepared");
    }

    #[test]
    fn journal_root_replacement_before_publish_keeps_evidence_and_publishes_nothing() {
        let original = br#"{"model":"openai/old"}"#;
        let fixture = Fixture::new("opencode.json", original);
        let baseline = fixture.baseline("1");
        let edits = vec![ModelEdit {
            field: ModelField::Root,
            value: Some("openai/new".into()),
        }];
        let (plan, _) = build_edit_plan(
            &baseline,
            "2".into(),
            "draft".into(),
            &edits,
            false,
            None,
            EntryOwnership::Proven,
        )
        .unwrap();
        let journal_dir = fixture.store.app_config_dir().join("opencode-undo");
        let moved = fixture.store.app_config_dir().join("opencode-undo-moved");
        let hook_dir = journal_dir.clone();
        let hook_moved = moved.clone();
        arm_before_publish(Box::new(move || {
            std::fs::rename(&hook_dir, &hook_moved).unwrap();
            std::fs::create_dir(&hook_dir).unwrap();
            std::fs::set_permissions(&hook_dir, std::fs::Permissions::from_mode(0o700)).unwrap();
        }));
        assert_eq!(
            publish_plan(&fixture.store, &plan),
            Err(Code::OpencodeRecoveryRequired)
        );
        assert_eq!(std::fs::read(&fixture.path).unwrap(), original);
        let journals: Vec<_> = std::fs::read_dir(&moved)
            .unwrap()
            .map(|entry| entry.unwrap().path())
            .filter(|path| {
                path.extension()
                    .is_some_and(|extension| extension == "json")
            })
            .collect();
        assert_eq!(journals.len(), 1);
        let saved: Value = serde_json::from_slice(&std::fs::read(&journals[0]).unwrap()).unwrap();
        assert_eq!(saved["state"], "prepared");
        assert!(!std::fs::read_dir(&journal_dir).unwrap().any(|entry| {
            entry
                .unwrap()
                .path()
                .extension()
                .is_some_and(|extension| extension == "json")
        }));
        let backup = std::fs::read_dir(fixture.path.parent().unwrap())
            .unwrap()
            .map(|entry| entry.unwrap().path())
            .find(|path| path.extension().is_some_and(|extension| extension == "bak"))
            .expect("backup");
        assert_eq!(std::fs::read(backup).unwrap(), original);
    }

    #[test]
    fn sync_router_does_not_authorize_undeclared_route_edits() {
        let fixture = Fixture::new("opencode.json", br#"{"model":"openai/old"}"#);
        let baseline = fixture.baseline("1");
        let mut provider = provider();
        provider["models"]["missing"] = json!({
            "name": "missing",
            "limit": {"context": 1, "output": 1},
            "capabilities": {
                "tools": false,
                "input": ["text"],
                "output": ["text"],
                "reasoning": {"supported": false}
            }
        });
        let binding = RouteBinding {
            paths: fixture.store.core_paths().unwrap(),
            settings: baseline.settings.clone(),
            generation: json!([1, 1, "up", {}]),
            provider,
            routes: BTreeSet::from(["build".into(), "missing".into()]),
        };
        let missing = vec![ModelEdit {
            field: ModelField::Root,
            value: Some("sluice/missing".into()),
        }];
        assert_eq!(
            route_needed(&baseline, &missing, true).err(),
            Some(Code::OpencodeConflict)
        );
        assert_eq!(
            build_edit_plan(
                &baseline,
                "2".into(),
                "draft".into(),
                &missing,
                true,
                Some(&binding),
                EntryOwnership::Proven,
            )
            .err(),
            Some(Code::OpencodeConflict)
        );

        assert_eq!(route_needed(&baseline, &[], true), Ok(true));
        let (sync_plan, _) = build_edit_plan(
            &baseline,
            "3".into(),
            "draft".into(),
            &[],
            true,
            Some(&binding),
            EntryOwnership::Absent,
        )
        .unwrap();
        publish_plan(&fixture.store, &sync_plan).unwrap();
        let saved = fixture.baseline("4");
        let projected = projection(&saved, None).unwrap();
        assert!(projected
            .router_models
            .iter()
            .any(|route| route == "sluice/missing"));
        let select = vec![ModelEdit {
            field: ModelField::Root,
            value: Some("sluice/missing".into()),
        }];
        let (select_plan, _) = build_edit_plan(
            &saved,
            "5".into(),
            "draft".into(),
            &select,
            false,
            Some(&binding),
            EntryOwnership::Proven,
        )
        .unwrap();
        assert_eq!(
            document::parse(&select_plan.next, Format::Json)
                .unwrap()
                .value["model"],
            "sluice/missing"
        );
    }

    #[test]
    fn journal_ancestor_sync_failure_publishes_nothing() {
        let original = br#"{"model":"openai/old"}"#;
        let fixture = Fixture::new("opencode.json", original);
        let baseline = fixture.baseline("1");
        let edits = vec![ModelEdit {
            field: ModelField::Root,
            value: Some("openai/new".into()),
        }];
        let (plan, _) = build_edit_plan(
            &baseline,
            "2".into(),
            "draft".into(),
            &edits,
            false,
            None,
            EntryOwnership::Proven,
        )
        .unwrap();
        std::fs::remove_dir_all(fixture.store.app_config_dir()).unwrap();
        undo::arm_fault(undo::CREATE_PARENT_SYNC);
        assert_eq!(
            publish_plan(&fixture.store, &plan),
            Err(Code::OpencodeRecoveryRequired)
        );
        assert_eq!(std::fs::read(&fixture.path).unwrap(), original);
        assert!(fixture.store.app_config_dir().exists());
        assert!(!fixture
            .store
            .app_config_dir()
            .join("opencode-undo")
            .exists());
        assert!(!std::fs::read_dir(fixture.path.parent().unwrap())
            .unwrap()
            .any(|entry| {
                entry
                    .unwrap()
                    .path()
                    .extension()
                    .is_some_and(|extension| extension == "bak")
            }));
    }

    #[test]
    fn journal_enumeration_error_is_recovery_required_not_partial_history() {
        let original = br#"{"model":"openai/old"}"#;
        let fixture = Fixture::new("opencode.json", original);
        let baseline = fixture.baseline("1");
        let edits = vec![ModelEdit {
            field: ModelField::Root,
            value: Some("openai/new".into()),
        }];
        let (plan, _) = build_edit_plan(
            &baseline,
            "2".into(),
            "draft".into(),
            &edits,
            false,
            None,
            EntryOwnership::Proven,
        )
        .unwrap();
        let id = publish_plan(&fixture.store, &plan).unwrap();
        let current = read_target(&fixture.path).unwrap();

        undo::arm_fault(undo::READDIR_AFTER_ENTRY);
        assert_eq!(
            undo::reconcile(
                &fixture.store,
                &baseline.target.path,
                &baseline.directory,
                current.raw.as_deref(),
                current.stamp.as_ref(),
            ),
            Err(Code::OpencodeRecoveryRequired)
        );
        undo::arm_fault(undo::READDIR_AFTER_ENTRY);
        assert_eq!(
            undo::load_completed(
                &fixture.store,
                &baseline.target.path,
                &baseline.directory,
                &id
            ),
            Err(Code::OpencodeRecoveryRequired)
        );

        assert_eq!(
            undo::reconcile(
                &fixture.store,
                &baseline.target.path,
                &baseline.directory,
                current.raw.as_deref(),
                current.stamp.as_ref(),
            ),
            Ok(Some(id.clone()))
        );
        assert_eq!(
            undo::load_completed(
                &fixture.store,
                &baseline.target.path,
                &baseline.directory,
                &id
            )
            .unwrap()
            .id,
            id
        );
    }

    #[test]
    fn undeclared_router_selection_requires_core_and_declares_the_route() {
        let fixture = Fixture::new(
            "opencode.json",
            br#"{"model":"sluice/r","agents":{"main":{"mode":"primary","model":"openai/old"}},"providers":{"sluice":{"package":"@opencode/ai/providers/openai-compatible","settings":{"baseURL":"http://127.0.0.1:19002/v1","apiKey":"{file:/fixture/state/data-token}"},"headers":{"X-ModelRouter-Client":"opencode"},"models":{}}}}"#,
        );
        let baseline = fixture.baseline("1");
        let projected = projection(&baseline, None).unwrap();
        assert!(projected.router_models.is_empty());
        assert_eq!(projected.fields[0].value.as_deref(), Some("sluice/r"));
        assert!(projected.router_ready);

        let select = vec![ModelEdit {
            field: ModelField::Agent {
                agent_id: "main".into(),
            },
            value: Some("sluice/r".into()),
        }];
        // The legacy entry exists, so the sync merge can declare the route
        // there; no Core binding means the write cannot be planned yet.
        assert_eq!(route_needed(&baseline, &select, false), Ok(true));
        assert_eq!(
            build_edit_plan(
                &baseline,
                "2".into(),
                "draft".into(),
                &select,
                false,
                None,
                EntryOwnership::Proven
            )
            .err(),
            Some(Code::ConnectFailed)
        );

        let mut provider = provider();
        provider["models"]["r"] = json!({
            "name": "r",
            "limit": {"context": 1, "output": 1},
            "capabilities": {
                "tools": false,
                "input": ["text"],
                "output": ["text"],
                "reasoning": {"supported": false}
            }
        });
        let binding = RouteBinding {
            paths: fixture.store.core_paths().unwrap(),
            settings: baseline.settings.clone(),
            generation: json!([1, 1, "up", {}]),
            provider,
            routes: BTreeSet::from(["build".into(), "r".into()]),
        };
        let (plan, preview) = build_edit_plan(
            &baseline,
            "3".into(),
            "draft".into(),
            &select,
            false,
            Some(&binding),
            EntryOwnership::Proven,
        )
        .unwrap();
        assert!(preview.lines.iter().any(|line| line.contains("输入上限")));
        let parsed = document::parse(&plan.next, Format::Json).unwrap().value;
        assert_eq!(parsed["agents"]["main"]["model"], "sluice/r");
        // The new declaration lands in the existing Router entry the reference
        // names; no second entry or unrelated rewrite is added.
        assert!(parsed["providers"]["sluice"]["models"]["r"].is_object());
        assert!(parsed["providers"].get("model-router").is_none());
    }

    #[test]
    fn undo_full_sync_restores_absence_and_keeps_later_members_and_comments() {
        let fixture = Fixture::new("opencode.json", b"{}");
        let baseline = fixture.baseline("1");
        let binding = RouteBinding {
            paths: fixture.store.core_paths().unwrap(),
            settings: baseline.settings.clone(),
            generation: json!([1, 1, "up", {}]),
            provider: provider(),
            routes: BTreeSet::from(["build".into()]),
        };
        let (sync_plan, _) = build_edit_plan(
            &baseline,
            "2".into(),
            "draft".into(),
            &[],
            true,
            Some(&binding),
            EntryOwnership::Absent,
        )
        .unwrap();
        publish_plan(&fixture.store, &sync_plan).unwrap();
        let after = read_target(&fixture.path).unwrap();
        let theme = document::apply(
            after.raw.as_ref().unwrap(),
            Format::Json,
            &[FieldChange {
                path: vec!["theme".into()],
                value: Some(json!("dark")),
            }],
        )
        .unwrap();
        std::fs::write(&fixture.path, &theme).unwrap();
        let saved = fixture.baseline("3");
        let id = undo::reconcile(
            &fixture.store,
            &saved.target.path,
            &saved.directory,
            saved.raw.as_deref(),
            saved.stamp.as_ref(),
        )
        .unwrap()
        .unwrap();
        let record =
            undo::load_completed(&fixture.store, &saved.target.path, &saved.directory, &id)
                .unwrap();
        let (undo_plan, _) = build_undo_plan(&saved, "4".into(), "draft".into(), &record).unwrap();
        assert_eq!(
            document::parse(&undo_plan.next, Format::Json)
                .unwrap()
                .value,
            json!({"theme": "dark"})
        );

        let fixture = Fixture::new("opencode.jsonc", b"{}");
        let baseline = fixture.baseline("1");
        let binding = RouteBinding {
            paths: fixture.store.core_paths().unwrap(),
            settings: baseline.settings.clone(),
            generation: json!([1, 1, "up", {}]),
            provider: provider(),
            routes: BTreeSet::from(["build".into()]),
        };
        let (sync_plan, _) = build_edit_plan(
            &baseline,
            "2".into(),
            "draft".into(),
            &[],
            true,
            Some(&binding),
            EntryOwnership::Absent,
        )
        .unwrap();
        publish_plan(&fixture.store, &sync_plan).unwrap();
        let after = read_target(&fixture.path).unwrap();
        let raw = String::from_utf8(after.raw.unwrap()).unwrap();
        let key = raw.find("\"providers\"").unwrap();
        let open = key + raw[key..].find('{').unwrap();
        let mut marked = raw.clone();
        marked.insert_str(open + 1, " // keep providers\n");
        assert_ne!(raw, marked);
        assert!(document::parse(marked.as_bytes(), Format::Jsonc).is_ok());
        std::fs::write(&fixture.path, &marked).unwrap();
        let saved = fixture.baseline("3");
        let id = undo::reconcile(
            &fixture.store,
            &saved.target.path,
            &saved.directory,
            saved.raw.as_deref(),
            saved.stamp.as_ref(),
        )
        .unwrap()
        .unwrap();
        let record =
            undo::load_completed(&fixture.store, &saved.target.path, &saved.directory, &id)
                .unwrap();
        let (undo_plan, _) = build_undo_plan(&saved, "4".into(), "draft".into(), &record).unwrap();
        let text = String::from_utf8(undo_plan.next).unwrap();
        assert!(text.contains("// keep providers"));
        assert!(text.contains("\"providers\""));
    }

    #[test]
    fn managed_enable_undoes_through_the_generic_editor_entry() {
        let fixture = managed_fixture();
        let undo_id = crate::opencode::managed::enable_for_test(
            &fixture.store,
            &fixture.target(),
            fixture.root.path(),
        )
        .unwrap();
        let enabled = std::fs::read(&fixture.path).unwrap();
        let enabled_value: Value = document::parse(&enabled, Format::Jsonc).unwrap().value;
        assert_eq!(enabled_value["plugins"].as_array().unwrap().len(), 2);
        let baseline = fixture.baseline("2");
        let record = undo::load_completed(
            &fixture.store,
            &baseline.target.path,
            &baseline.directory,
            &undo_id,
        )
        .unwrap();
        let owned = record.owned_plugin.as_ref().unwrap();
        assert!(owned.after);
        assert!(owned.entry.get("package").is_some());
        assert!(record
            .fields
            .iter()
            .all(|field| field.path.first().map(String::as_str) != Some("plugins")));

        let changed = document::apply(
            &enabled,
            Format::Jsonc,
            &[FieldChange {
                path: vec!["unrelatedAfterEnable".into()],
                value: Some(json!(true)),
            }],
        )
        .unwrap();
        std::fs::write(&fixture.path, &changed).unwrap();

        let (next, lines) = undo_via_editor(&fixture.store, &fixture.target(), &undo_id).unwrap();
        assert_eq!(std::fs::read(&fixture.path).unwrap(), next);
        let text = String::from_utf8(next).unwrap();
        assert!(text.contains("// keep root comment"));
        assert!(text.contains("// keep plugin comment"));
        assert!(!text.contains("opencode-managed-switch"));
        let value: Value = document::parse(text.as_bytes(), Format::Jsonc)
            .unwrap()
            .value;
        assert_eq!(value["model"], "local-router/build");
        assert!(value["providers"].get("modelrouter-managed").is_none());
        assert_eq!(
            value["providers"]["other"]["settings"]["apiKey"],
            "SECRET_SENTINEL"
        );
        assert_eq!(value["unrelatedAfterEnable"], true);
        assert_eq!(value["plugins"].as_array().unwrap().len(), 1);
        assert_eq!(value["plugins"][0]["package"], "/synthetic/existing");
        let preview = lines.join("\n");
        assert!(!preview.contains("SECRET_SENTINEL"));
        assert!(!preview.contains("capability.json"));
    }

    #[test]
    fn managed_enable_undo_survives_a_new_native_context() {
        let fixture = managed_fixture();
        let undo_id = crate::opencode::managed::enable_for_test(
            &fixture.store,
            &fixture.target(),
            fixture.root.path(),
        )
        .unwrap();
        let reloaded = SettingsStore::new(
            fixture.root.path().join("home"),
            fixture.root.path().join("config"),
            Arc::new(Idle),
        );
        let (next, _) = undo_via_editor(&reloaded, &fixture.target(), &undo_id).unwrap();
        let value: Value = document::parse(&next, Format::Jsonc).unwrap().value;
        assert_eq!(value["model"], "local-router/build");
        assert!(value["providers"].get("modelrouter-managed").is_none());
        assert_eq!(value["plugins"].as_array().unwrap().len(), 1);
        assert_eq!(value["plugins"][0]["package"], "/synthetic/existing");
    }

    #[test]
    fn plugin_only_managed_journal_undoes_through_the_generic_editor_entry() {
        let fixture = Fixture::new("opencode.jsonc", b"{}\n");
        crate::opencode::managed::enable_for_test(
            &fixture.store,
            &fixture.target(),
            fixture.root.path(),
        )
        .unwrap();
        let enabled = std::fs::read(&fixture.path).unwrap();
        let without_plugin =
            document::remove_member_bytes(&enabled, Format::Jsonc, "plugins").unwrap();
        std::fs::write(&fixture.path, &without_plugin).unwrap();
        let undo_id = crate::opencode::managed::enable_for_test(
            &fixture.store,
            &fixture.target(),
            fixture.root.path(),
        )
        .unwrap();
        let (next, _) = undo_via_editor(&fixture.store, &fixture.target(), &undo_id).unwrap();
        let value: Value = document::parse(&next, Format::Jsonc).unwrap().value;
        assert!(value.get("plugins").is_none());
        assert_eq!(value["model"], "modelrouter-managed/modelresponses");
        assert!(value["providers"].get("modelrouter-managed").is_some());
        assert_eq!(
            value,
            document::parse(&without_plugin, Format::Jsonc)
                .unwrap()
                .value
        );
    }

    #[test]
    fn managed_undo_conflicts_without_partial_write_when_plugin_array_drifted() {
        let fixture = managed_fixture();
        let undo_id = crate::opencode::managed::enable_for_test(
            &fixture.store,
            &fixture.target(),
            fixture.root.path(),
        )
        .unwrap();
        let enabled = std::fs::read(&fixture.path).unwrap();

        let appended = document::append_array_entry(
            &enabled,
            Format::Jsonc,
            "plugins",
            br#"{"package":"/synthetic/user-added"}"#,
        )
        .unwrap();
        std::fs::write(&fixture.path, &appended).unwrap();
        assert_eq!(
            undo_via_editor(&fixture.store, &fixture.target(), &undo_id).err(),
            Some(Code::OpencodeConflict)
        );
        assert_eq!(std::fs::read(&fixture.path).unwrap(), appended);

        let text = String::from_utf8(enabled).unwrap();
        let modified = text.replace(r#""epoch":"1""#, r#""epoch":"2""#);
        assert_ne!(text, modified);
        std::fs::write(&fixture.path, &modified).unwrap();
        assert_eq!(
            undo_via_editor(&fixture.store, &fixture.target(), &undo_id).err(),
            Some(Code::OpencodeConflict)
        );
        assert_eq!(std::fs::read(&fixture.path).unwrap(), modified.as_bytes());
    }

    #[test]
    fn undo_of_the_managed_undo_restores_the_plugin_entry() {
        let fixture = managed_fixture();
        let undo_id = crate::opencode::managed::enable_for_test(
            &fixture.store,
            &fixture.target(),
            fixture.root.path(),
        )
        .unwrap();
        undo_via_editor(&fixture.store, &fixture.target(), &undo_id).unwrap();
        let baseline = fixture.baseline("2");
        let id = undo::reconcile(
            &fixture.store,
            &baseline.target.path,
            &baseline.directory,
            baseline.raw.as_deref(),
            baseline.stamp.as_ref(),
        )
        .unwrap()
        .unwrap();
        let (next, _) = undo_via_editor(&fixture.store, &fixture.target(), &id).unwrap();
        let value: Value = document::parse(&next, Format::Jsonc).unwrap().value;
        assert_eq!(value["model"], "modelrouter-managed/modelresponses");
        assert!(value["providers"].get("modelrouter-managed").is_some());
        let plugins = value["plugins"].as_array().unwrap();
        assert_eq!(plugins.len(), 2);
        assert!(plugins.iter().any(|entry| {
            entry
                .get("package")
                .and_then(Value::as_str)
                .is_some_and(|package| package.ends_with("/resource"))
        }));
    }

    #[test]
    fn journal_without_owned_plugin_metadata_stays_readable_and_generic_undo_works() {
        let fixture = Fixture::new(
            "opencode.jsonc",
            br#"{"model":"openai/old","plugins":[{"package":"/synthetic/keep"}]}"#,
        );
        let baseline = fixture.baseline("1");
        let edits = vec![ModelEdit {
            field: ModelField::Root,
            value: Some("openai/new".into()),
        }];
        let (plan, _) = build_edit_plan(
            &baseline,
            "2".into(),
            "draft".into(),
            &edits,
            false,
            None,
            EntryOwnership::Proven,
        )
        .unwrap();
        publish_plan(&fixture.store, &plan).unwrap();
        let journal_dir = fixture.store.app_config_dir().join("opencode-undo");
        let journal = std::fs::read_dir(&journal_dir)
            .unwrap()
            .map(|entry| entry.unwrap().path())
            .find(|path| {
                path.extension()
                    .is_some_and(|extension| extension == "json")
            })
            .unwrap();
        let raw = std::fs::read(&journal).unwrap();
        let value: Value = serde_json::from_slice(&raw).unwrap();
        assert!(value.get("owned_plugin").is_none());
        let record: UndoRecord = serde_json::from_slice(&raw).unwrap();
        assert!(record.owned_plugin.is_none());
        let (next, _) = undo_via_editor(&fixture.store, &fixture.target(), &record.id).unwrap();
        let parsed: Value = document::parse(&next, Format::Jsonc).unwrap().value;
        assert_eq!(parsed["model"], "openai/old");
        assert_eq!(parsed["plugins"], json!([{"package": "/synthetic/keep"}]));
    }

    #[test]
    fn journal_with_unattributed_plugin_change_is_refused() {
        let fixture = Fixture::new(
            "opencode.jsonc",
            br#"{"model":"openai/old","plugins":[{"package":"/synthetic/keep"}]}"#,
        );
        let baseline = fixture.baseline("1");
        let next = br#"{"model":"openai/new","plugins":[{"package":"/synthetic/keep"},{"package":"/synthetic/managed"}]}"#.to_vec();
        let record = completed_record(&fixture, &baseline, next.clone());
        assert!(record.owned_plugin.is_none());
        assert_eq!(
            undo::plan_undo(&record, &next, Format::Jsonc, None).err(),
            Some(Code::OpencodeConflict)
        );
    }

    #[test]
    fn owned_plugin_metadata_must_match_the_journal_bytes() {
        let fixture = Fixture::new(
            "opencode.jsonc",
            br#"{"model":"openai/old","plugins":[{"package":"/synthetic/keep"}]}"#,
        );
        let baseline = fixture.baseline("1");
        let next = br#"{"model":"openai/new","plugins":[{"package":"/synthetic/keep"},{"package":"/synthetic/managed"}]}"#.to_vec();
        let mut record = completed_record(&fixture, &baseline, next.clone());
        record.owned_plugin = Some(undo::OwnedPluginChange {
            entry: json!({"package": "/synthetic/other"}),
            after: true,
        });
        assert_eq!(
            undo::plan_undo(&record, &next, Format::Jsonc, None).err(),
            Some(Code::OpencodeRecoveryRequired)
        );
    }

    #[test]
    fn journal_cannot_represent_plugin_changes_as_leaf_fields() {
        let fixture = Fixture::new(
            "opencode.jsonc",
            br#"{"model":"openai/old","plugins":[{"package":"/synthetic/keep"}]}"#,
        );
        let baseline = fixture.baseline("1");
        let next = br#"{"model":"openai/new","plugins":[{"package":"/synthetic/keep"},{"package":"/synthetic/managed"}]}"#.to_vec();
        let mut record = completed_record(&fixture, &baseline, next.clone());
        record.fields.push(UndoField {
            path: vec!["plugins".into()],
            before: None,
            after: Some(json!([{"package": "/synthetic/managed"}])),
        });
        assert_eq!(
            undo::plan_undo(&record, &next, Format::Jsonc, None).err(),
            Some(Code::OpencodeRecoveryRequired)
        );
    }

    #[test]
    fn merge_adds_the_canonical_entry_without_rewriting_legacy_references() {
        let raw = br#"{
  // keep root comment
  "model": "local-router/build#high",
  "small_model": "local-router/build",
  "agent": {"legacy": {"mode": "primary", "model": "local-router/build#fast"}},
  "agents": {
    "coder": {"mode": "primary", "model": "local-router/build#high"},
    "sub": {"mode": "primary", "model": "openai/gpt-5"}
  },
  "providers": {
    "other": {"settings": {"apiKey": "{env:PRIVATE_SENTINEL}"}},
    "local-router": {
      "package": "@opencode/ai/providers/openai-compatible/responses",
      "settings": {"baseURL": "http://127.0.0.1:1/v1", "apiKey": "{env:PRIVATE_SENTINEL}", "custom": "KEEP"},
      "headers": {"X-ModelRouter-Client": "opencode"},
      "models": {
        "old": {"name": "old", "variants": {"high": {}}},
        "build": {"name": "old-build", "variants": {"high": {}, "fast": {}}}
      },
      "unknown": "KEEP"
    }
  },
  "unknownRoot": "KEEP"
}
"#;
        let fixture = Fixture::new("opencode.jsonc", raw);
        let baseline = fixture.baseline("1");
        let changes = merge_router(&baseline.value, &provider()).unwrap();
        let fields: Vec<FieldChange> = changes
            .iter()
            .map(|change| FieldChange {
                path: change.path.clone(),
                value: change.after.clone(),
            })
            .collect();
        let next = document::apply(raw, Format::Jsonc, &fields).unwrap();
        let text = String::from_utf8(next.clone()).unwrap();
        for kept in [
            "// keep root comment",
            "\"custom\": \"KEEP\"",
            "\"unknown\": \"KEEP\"",
            "\"unknownRoot\": \"KEEP\"",
            "\"model\": \"local-router/build#high\"",
            "\"small_model\": \"local-router/build\"",
            "\"model\": \"local-router/build#fast\"",
        ] {
            assert!(text.contains(kept), "lost {kept}: {text}");
        }
        // A provider-only write owns only the canonical entry; it neither
        // rewrites nor deletes any existing reference or legacy entry.
        assert!(changes.iter().all(|change| {
            change.path.first().is_some_and(|map| map == "providers")
                && change.path.get(1).is_some_and(|id| id == "sluice")
        }));

        let parsed = document::parse(&next, Format::Jsonc).unwrap().value;
        assert_eq!(parsed["model"], "local-router/build#high");
        assert_eq!(parsed["small_model"], "local-router/build");
        assert_eq!(
            parsed["agent"]["legacy"]["model"],
            "local-router/build#fast"
        );
        assert_eq!(
            parsed["agents"]["coder"]["model"],
            "local-router/build#high"
        );
        assert_eq!(parsed["agents"]["sub"]["model"], "openai/gpt-5");
        assert!(parsed["providers"].get("model-router").is_none());

        assert_eq!(
            parsed["providers"]["sluice"]["package"],
            "@opencode/ai/providers/openai-compatible/responses"
        );
        assert_eq!(
            parsed["providers"]["sluice"]["settings"]["baseURL"],
            "http://127.0.0.1:19002/v1"
        );
        assert_eq!(
            parsed["providers"]["sluice"]["settings"]["apiKey"],
            "{file:/fixture/state/data-token}"
        );
        assert_eq!(
            parsed["providers"]["sluice"]["models"]["build"]["name"],
            "build"
        );

        // The legacy entry is kept for existing sessions and never rewritten.
        assert_eq!(
            parsed["providers"]["local-router"]["settings"]["baseURL"],
            "http://127.0.0.1:1/v1"
        );
        assert_eq!(
            parsed["providers"]["local-router"]["settings"]["apiKey"],
            "{env:PRIVATE_SENTINEL}"
        );
        assert_eq!(
            parsed["providers"]["local-router"]["settings"]["custom"],
            "KEEP"
        );
        assert_eq!(
            parsed["providers"]["local-router"]["models"]["build"]["name"],
            "old-build"
        );
        assert_eq!(
            parsed["providers"]["local-router"]["models"]["old"]["variants"]["high"],
            json!({})
        );
        assert_eq!(parsed["providers"]["local-router"]["unknown"], "KEEP");
        assert_eq!(
            parsed["providers"]["other"]["settings"]["apiKey"],
            "{env:PRIVATE_SENTINEL}"
        );
    }

    #[test]
    fn merge_updates_only_the_canonical_entry_and_keeps_legacy_bytes() {
        let raw = br#"{
  "model": "local-router/build",
  "providers": {
    "local-router": {
      "package": "@opencode/ai/providers/openai-compatible/responses",
      "settings": {"baseURL": "http://127.0.0.1:1/v1", "apiKey": "old"},
      "models": {}
    },
    "sluice": {
      "package": "@opencode/ai/providers/openai-compatible/responses",
      "settings": {"baseURL": "http://127.0.0.1:2/v1", "apiKey": "old2"},
      "headers": {"X-ModelRouter-Client": "custom"},
      "models": {},
      "keep": "KEEP"
    }
  }
}
"#;
        let fixture = Fixture::new("opencode.json", raw);
        let baseline = fixture.baseline("1");
        let changes = merge_router_owned(&baseline.value, &provider()).unwrap();
        let fields: Vec<FieldChange> = changes
            .iter()
            .map(|change| FieldChange {
                path: change.path.clone(),
                value: change.after.clone(),
            })
            .collect();
        let next = document::apply(raw, Format::Json, &fields).unwrap();
        let parsed = document::parse(&next, Format::Json).unwrap().value;
        assert_eq!(
            parsed["providers"]["sluice"]["settings"]["baseURL"],
            "http://127.0.0.1:19002/v1"
        );
        assert_eq!(
            parsed["providers"]["sluice"]["settings"]["apiKey"],
            "{file:/fixture/state/data-token}"
        );
        assert_eq!(
            parsed["providers"]["sluice"]["models"]["build"]["name"],
            "build"
        );
        assert_eq!(
            parsed["providers"]["sluice"]["headers"]["X-ModelRouter-Client"],
            "opencode"
        );
        assert_eq!(parsed["providers"]["sluice"]["keep"], "KEEP");

        // Pre-rename entries are read-only input for the ordinary writer.
        assert_eq!(
            parsed["providers"]["local-router"]["settings"]["baseURL"],
            "http://127.0.0.1:1/v1"
        );
        assert_eq!(
            parsed["providers"]["local-router"]["settings"]["apiKey"],
            "old"
        );
        assert_eq!(parsed["providers"]["local-router"]["models"], json!({}));
        assert!(parsed["providers"]["local-router"].get("headers").is_none());
        assert_eq!(parsed["model"], "local-router/build");
    }

    #[test]
    fn canonical_writer_never_recreates_a_pre_rename_alias() {
        let raw = br#"{
  "providers": {
    "sluice": {
      "package": "@opencode/ai/providers/openai-compatible/responses",
      "settings": {"baseURL": "http://127.0.0.1:1/v1", "apiKey": "old"},
      "models": {}
    },
    "model-router": {"package": "third-party", "settings": {"note": "KEEP"}},
    "local-router": {"package": "third-party", "settings": {"note": "KEEP"}}
  }
}
"#;
        let fixture = Fixture::new("opencode.json", raw);
        let baseline = fixture.baseline("1");
        let before = baseline.value["providers"].clone();
        let changes = merge_router_owned(&baseline.value, &provider()).unwrap();
        assert!(changes.iter().all(|change| {
            change.path.get(0).is_none_or(|map| map != "provider")
                && change.path.get(1).is_none_or(|id| id == "sluice")
        }));
        assert!(!changes.iter().any(|change| {
            change
                .path
                .iter()
                .any(|part| part == "model-router" || part == "local-router")
        }));
        let fields: Vec<FieldChange> = changes
            .iter()
            .map(|change| FieldChange {
                path: change.path.clone(),
                value: change.after.clone(),
            })
            .collect();
        let next = document::apply(raw, Format::Json, &fields).unwrap();
        let parsed = document::parse(&next, Format::Json).unwrap().value;
        assert_eq!(parsed["providers"]["model-router"], before["model-router"]);
        assert_eq!(parsed["providers"]["local-router"], before["local-router"]);
    }

    #[test]
    fn merge_refuses_a_foreign_model_router_entry() {
        for raw in [
            br#"{"providers":{"sluice":{"package":"other/gateway","settings":{"baseURL":"http://example.invalid/v1"},"models":{}}}}"#.as_slice(),
            br#"{"providers":{"sluice":false}}"#.as_slice(),
            br#"{"providers":{"sluice":{"settings":[]}}}"#.as_slice(),
        ] {
            let fixture = Fixture::new("opencode.json", raw);
            let baseline = fixture.baseline("1");
            assert_eq!(
                merge_router(&baseline.value, &provider()).err(),
                Some(Code::OpencodeConflict),
                "{}",
                String::from_utf8_lossy(raw)
            );
        }
    }

    #[test]
    fn undo_of_router_upgrade_removes_the_new_entry_and_preserves_references() {
        let raw = br#"{
  // keep root comment
  "model": "local-router/build#high",
  "small_model": "local-router/build",
  "agents": {"coder": {"mode": "primary", "model": "local-router/build#high"}},
  "providers": {
    "local-router": {
      "package": "@opencode/ai/providers/openai-compatible/responses",
      "settings": {"baseURL": "http://127.0.0.1:1/v1", "apiKey": "{env:OLD}"},
      "headers": {"X-ModelRouter-Client": "opencode"},
      "models": {
        "old": {"name": "old"},
        "build": {"name": "old-build", "variants": {"high": {}, "fast": {}}}
      },
      "unknown": "KEEP"
    }
  },
  "unknownRoot": "KEEP"
}
"#;
        let fixture = Fixture::new("opencode.jsonc", raw);
        let baseline = fixture.baseline("1");
        let binding = RouteBinding {
            paths: fixture.store.core_paths().unwrap(),
            settings: baseline.settings.clone(),
            generation: json!([1, 1, "up", {}]),
            provider: provider(),
            routes: BTreeSet::from(["build".into()]),
        };
        let (plan, preview) = build_edit_plan(
            &baseline,
            "2".into(),
            "draft".into(),
            &[],
            true,
            Some(&binding),
            EntryOwnership::Absent,
        )
        .unwrap();
        let preview = preview.lines.join("\n");
        assert!(preview.contains("sluice"));
        publish_plan(&fixture.store, &plan).unwrap();

        let saved = fixture.baseline("3");
        let saved_value = document::parse(saved.raw.as_ref().unwrap(), Format::Jsonc)
            .unwrap()
            .value;
        assert!(saved_value["providers"]["sluice"].is_object());
        // The provider-only write never moved an existing reference.
        assert_eq!(saved_value["model"], "local-router/build#high");
        assert_eq!(
            saved_value["agents"]["coder"]["model"],
            "local-router/build#high"
        );

        let id = undo::reconcile(
            &fixture.store,
            &saved.target.path,
            &saved.directory,
            saved.raw.as_deref(),
            saved.stamp.as_ref(),
        )
        .unwrap()
        .unwrap();
        let (restored, lines) = undo_via_editor(&fixture.store, &fixture.target(), &id).unwrap();
        let text = String::from_utf8(restored.clone()).unwrap();
        assert!(text.contains("// keep root comment"));
        let parsed = document::parse(&restored, Format::Jsonc).unwrap().value;
        assert!(parsed["providers"].get("sluice").is_none());
        assert_eq!(
            parsed["providers"]["local-router"]["settings"]["baseURL"],
            "http://127.0.0.1:1/v1"
        );
        assert_eq!(
            parsed["providers"]["local-router"]["settings"]["apiKey"],
            "{env:OLD}"
        );
        assert_eq!(
            parsed["providers"]["local-router"]["models"]["build"]["name"],
            "old-build"
        );
        assert_eq!(
            parsed["providers"]["local-router"]["models"]["build"]["variants"],
            json!({"high": {}, "fast": {}})
        );
        assert_eq!(
            parsed["providers"]["local-router"]["models"]["old"]["name"],
            "old"
        );
        assert_eq!(parsed["providers"]["local-router"]["unknown"], "KEEP");
        assert_eq!(parsed["model"], "local-router/build#high");
        assert_eq!(parsed["small_model"], "local-router/build");
        assert_eq!(
            parsed["agents"]["coder"]["model"],
            "local-router/build#high"
        );
        assert_eq!(parsed["unknownRoot"], "KEEP");
        assert!(lines.iter().any(|line| line.contains("sluice")));
    }

    #[test]
    fn completed_journal_proves_ownership_only_while_its_fields_still_match() {
        let fixture = Fixture::new("opencode.json", b"{}");
        let baseline = fixture.baseline("1");
        assert_eq!(
            entry_ownership(&fixture.store, &baseline, Version::V2),
            Ok(EntryOwnership::Absent)
        );
        let binding = RouteBinding {
            paths: fixture.store.core_paths().unwrap(),
            settings: baseline.settings.clone(),
            generation: json!([1, 1, "up", {}]),
            provider: provider(),
            routes: BTreeSet::from(["build".into()]),
        };
        let (plan, _) = build_edit_plan(
            &baseline,
            "2".into(),
            "draft".into(),
            &[],
            true,
            Some(&binding),
            EntryOwnership::Absent,
        )
        .unwrap();
        publish_plan(&fixture.store, &plan).unwrap();

        let saved = fixture.baseline("3");
        assert_eq!(
            entry_ownership(&fixture.store, &saved, Version::V2),
            Ok(EntryOwnership::Proven)
        );
        let written = saved.value.clone();
        // The record is bound to this file: identical bytes elsewhere prove nothing.
        let other = fixture.path.with_file_name("other.json");
        std::fs::write(&other, saved.raw.as_ref().unwrap()).unwrap();
        assert_eq!(
            new_entry_ownership(
                &fixture.store,
                &other,
                &saved.directory,
                &saved.value,
                Version::V2,
            ),
            Ok(EntryOwnership::Absent)
        );
        // An empty entry has no ownership proof, just like a foreign entry.
        assert_eq!(
            new_entry_ownership(
                &fixture.store,
                &fixture.path,
                &saved.directory,
                &json!({"providers": {"sluice": {}}}),
                Version::V2,
            ),
            Ok(EntryOwnership::Absent)
        );

        // Any recorded leaf that no longer matches stops proving ownership, so
        // the same file is treated as foreign configuration.
        let tampered = document::apply(
            saved.raw.as_ref().unwrap(),
            saved.format,
            &[FieldChange {
                path: vec![
                    "providers".into(),
                    "sluice".into(),
                    "settings".into(),
                    "baseURL".into(),
                ],
                value: Some(json!("http://127.0.0.1:1/v1")),
            }],
        )
        .unwrap();
        std::fs::write(&fixture.path, &tampered).unwrap();
        let tampered_baseline = fixture.baseline("4");
        assert_eq!(
            entry_ownership(&fixture.store, &tampered_baseline, Version::V2),
            Ok(EntryOwnership::Absent)
        );
        assert_eq!(
            build_edit_plan(
                &tampered_baseline,
                "5".into(),
                "draft".into(),
                &[],
                true,
                Some(&binding),
                EntryOwnership::Absent,
            )
            .err(),
            Some(Code::OpencodeConflict)
        );

        // Without the completed record even identical content is unprovable.
        std::fs::remove_dir_all(fixture.store.app_config_dir().join("opencode-undo")).unwrap();
        assert_eq!(
            new_entry_ownership(
                &fixture.store,
                &fixture.path,
                &saved.directory,
                &written,
                Version::V2,
            ),
            Ok(EntryOwnership::Absent)
        );
    }

    #[test]
    fn merge_refuses_a_router_entry_in_the_opposite_provider_map() {
        for (version, raw, generated) in [
            (
                Version::V2,
                r#"{"provider":{"sluice":{"models":{}}}}"#,
                provider(),
            ),
            (
                Version::V1,
                r#"{"providers":{"sluice":{"models":{}}}}"#,
                provider_v1(),
            ),
        ] {
            let current: Value = serde_json::from_str(raw).unwrap();
            assert_eq!(
                merge_provider(&current, &generated, version, EntryOwnership::Proven).err(),
                Some(Code::OpencodeConflict),
                "{raw}"
            );
        }
        for (version, raw, generated) in [
            (Version::V2, r#"{"provider":{"sluice":{}}}"#, provider()),
            (Version::V1, r#"{"providers":{"sluice":{}}}"#, provider_v1()),
        ] {
            let current: Value = serde_json::from_str(raw).unwrap();
            assert_eq!(
                merge_provider(&current, &generated, version, EntryOwnership::Proven).err(),
                Some(Code::OpencodeConflict),
                "{raw}"
            );
        }
        for (version, raw, generated) in [
            (Version::V2, r#"{"provider":false}"#, provider()),
            (Version::V1, r#"{"providers":[]}"#, provider_v1()),
        ] {
            let current: Value = serde_json::from_str(raw).unwrap();
            assert_eq!(
                merge_provider(&current, &generated, version, EntryOwnership::Proven).err(),
                Some(Code::OpencodeConflict),
                "{raw}"
            );
        }
    }

    #[test]
    fn projection_resolves_each_router_id_once_with_the_native_entry_shadowing_v1() {
        let value: Value = serde_json::from_str(
            r#"{
              "provider": {
                "local-router": {"models": {"old": {}, "build": {"variants": {"high": {}}}}},
                "sluice": {"models": {"stale": {}}}
              },
              "providers": {
                "sluice": {"models": {"build": {"variants": {"high": {}}}}}
              }
            }"#,
        )
        .unwrap();
        assert_eq!(
            declared_router_refs(&value).into_iter().collect::<Vec<_>>(),
            vec![
                "local-router/build",
                "local-router/build#high",
                "local-router/old",
                "sluice/build",
                "sluice/build#high"
            ]
        );
        assert!(router_ref_declared(
            &value,
            &parse_router_ref("sluice/build#high").unwrap()
        ));
        assert!(!router_ref_declared(
            &value,
            &parse_router_ref("sluice/build#fast").unwrap()
        ));
        // The v1 entry for the same id is shadowed and never contributes models.
        assert!(!router_ref_declared(
            &value,
            &parse_router_ref("sluice/stale").unwrap()
        ));
        assert!(!declared_router_refs(&value)
            .iter()
            .any(|reference| reference == "sluice/stale"));
    }

    #[test]
    fn router_policy_refuses_disabled_unreadable_and_unlisted_configurations() {
        for (raw, expected) in [
            (
                r#"{"disabled_providers":["sluice"]}"#,
                Some(Code::OpencodeConflict),
            ),
            (r#"{"disabled_providers":[]}"#, None),
            (
                r#"{"disabled_providers":[1]}"#,
                Some(Code::OpencodeConflict),
            ),
            (
                r#"{"disabled_providers":"sluice"}"#,
                Some(Code::OpencodeConflict),
            ),
            (
                r#"{"enabled_providers":["other"]}"#,
                Some(Code::OpencodeConflict),
            ),
            (r#"{"enabled_providers":["sluice"]}"#, None),
            (
                r#"{"enabled_providers":"sluice"}"#,
                Some(Code::OpencodeConflict),
            ),
        ] {
            let current: Value = serde_json::from_str(raw).unwrap();
            assert_eq!(
                merge_provider(&current, &provider(), Version::V2, EntryOwnership::Proven).err(),
                expected,
                "{raw}"
            );
        }

        let fixture = Fixture::new(
            "opencode.json",
            br#"{"disabled_providers":["sluice"],"providers":{"sluice":{"settings":{},"models":{"build":{}}}}}"#,
        );
        let projected = projection(&fixture.baseline("1"), None).unwrap();
        assert!(!projected.router_ready);
        assert!(projected
            .warnings
            .iter()
            .any(|warning| warning.contains("禁用了 sluice")));
    }

    #[test]
    fn provider_write_preserves_legacy_object_references_and_missing_routes() {
        let raw = br#"{
  "model": {"providerID": "model-router", "model": "removed-route"},
  "agents": {"coder": {"mode": "primary", "model": {"providerID": "local-router", "model": "build", "variant": "high"}}},
  "providers": {"local-router": {
    "package": "@opencode/ai/providers/openai-compatible/responses",
    "settings": {"baseURL": "http://127.0.0.1:1/v1", "apiKey": "old"},
    "models": {"build": {"name": "old", "variants": {"high": {"effort": "high"}}}}
  }}
}"#;
        let fixture = Fixture::new("opencode.json", raw);
        let baseline = fixture.baseline("1");
        // The generated provider declares no `removed-route`: a legacy
        // reference to it must not block creating the canonical entry.
        let changes = merge_router(&baseline.value, &provider()).unwrap();
        assert!(changes.iter().all(|change| {
            change.path.first().is_some_and(|map| map == "providers")
                && change.path.get(1).is_some_and(|id| id == "sluice")
        }));
        let fields: Vec<_> = changes
            .iter()
            .map(|change| FieldChange {
                path: change.path.clone(),
                value: change.after.clone(),
            })
            .collect();
        let next = document::apply(raw, Format::Json, &fields).unwrap();
        let text = String::from_utf8(next.clone()).unwrap();
        for kept in [
            r#""model": {"providerID": "model-router", "model": "removed-route"}"#,
            r#""model": {"providerID": "local-router", "model": "build", "variant": "high"}"#,
        ] {
            assert!(text.contains(kept), "lost {kept}: {text}");
        }
        let parsed = document::parse(&next, Format::Json).unwrap().value;
        assert_eq!(
            parsed["model"],
            json!({"providerID": "model-router", "model": "removed-route"})
        );
        assert_eq!(
            parsed["agents"]["coder"]["model"],
            json!({"providerID": "local-router", "model": "build", "variant": "high"})
        );
        assert_eq!(
            parsed["providers"]["local-router"],
            baseline.value["providers"]["local-router"]
        );
        assert!(parsed["providers"]["sluice"]["models"]["build"]
            .get("variants")
            .is_none());
        assert!(parsed["providers"]["sluice"]["models"]
            .get("removed-route")
            .is_none());
        let text = preview_lines(&changes).join("\n");
        assert!(!text.contains("effort"), "{text}");
    }

    #[test]
    fn new_editor_file_cannot_be_recreated_after_save_and_delete() {
        let fixture = Fixture::new("new.json", b"");
        let mut plans = super::super::PlanState::default();
        plans
            .select(Some(fixture.path.clone()), true, true)
            .unwrap();
        let target = plans.target_for_editor(&fixture.store).unwrap();
        let baseline =
            read_selected_baseline(&fixture.store, &mut plans, target.clone(), "1".into()).unwrap();
        let (plan, _) = build_edit_plan(
            &baseline,
            "2".into(),
            "draft".into(),
            &[ModelEdit {
                field: ModelField::Root,
                value: Some("openai/new".into()),
            }],
            false,
            None,
            EntryOwnership::Absent,
        )
        .unwrap();
        plans
            .publish_selected(|| publish_plan(&fixture.store, &plan))
            .unwrap();
        std::fs::remove_file(&target.path).unwrap();
        assert_eq!(
            read_selected_baseline(&fixture.store, &mut plans, target, "3".into()).err(),
            Some(Code::OpencodeTargetMissing)
        );
    }

    #[test]
    fn sibling_guard_refuses_unsafe_default_overrides() {
        for (sibling, expected) in [
            (
                br#"{"providers":{"sluice":{"models":{"build":{}}}}}"#.as_slice(),
                Err(Code::OpencodeConflict),
            ),
            (
                br#"{"provider":{"local-router":{"settings":{}}}}"#.as_slice(),
                Err(Code::OpencodeConflict),
            ),
            (
                br#"{"agents":{"coder":{"model":"local-router/build#high"}}}"#.as_slice(),
                Err(Code::OpencodeConflict),
            ),
            (
                br#"{"disabled_providers":["sluice"]}"#.as_slice(),
                Err(Code::OpencodeConflict),
            ),
            (
                br#"{"enabled_providers":[]}"#.as_slice(),
                Err(Code::OpencodeConflict),
            ),
            (br#"{"enabled_providers":["sluice"]}"#.as_slice(), Ok(())),
            (br#"bad json"#.as_slice(), Err(Code::OpencodeConflict)),
            (br#"[]"#.as_slice(), Err(Code::OpencodeConflict)),
        ] {
            let fixture = Fixture::new("opencode.json", br#"{"theme":"dark"}"#);
            std::fs::write(fixture.path.with_file_name("opencode.jsonc"), sibling).unwrap();
            assert_eq!(
                sibling_guard(&fixture.default_target()).map(|_| ()),
                expected,
                "{}",
                String::from_utf8_lossy(sibling)
            );
        }

        // Only the default JSON target has a JSONC override; absence is still
        // recorded so commit can refuse a file that appears later.
        let fixture = Fixture::new("extra.json", br#"{"theme":"dark"}"#);
        assert!(sibling_guard(&fixture.target()).unwrap().is_none());
        assert!(sibling_guard(&fixture.default_target()).unwrap().is_some());
    }

    #[test]
    fn editor_sibling_checks_the_edited_agent_and_actual_router_provider() {
        let mut value = json!({"agents":{"reviewer":{"mode":"subagent","model":"openai/old"}}});
        value["providers"]["local-router"] = provider();
        let fixture = Fixture::new("opencode.json", &serde_json::to_vec(&value).unwrap());
        let baseline = read_baseline(&fixture.store, fixture.default_target(), "1".into()).unwrap();
        let edits = [ModelEdit {
            field: ModelField::Agent {
                agent_id: "reviewer".into(),
            },
            value: Some("local-router/build".into()),
        }];
        let preview = || {
            build_edit_plan(
                &baseline,
                "2".into(),
                "draft".into(),
                &edits,
                false,
                None,
                EntryOwnership::Absent,
            )
        };
        let path = fixture.path.with_file_name("opencode.jsonc");
        for conflict in [
            r#"{"disabled_providers":["local-router"]}"#,
            r#"{"providers":{"local-router":{"settings":{"baseURL":"http://other"}}}}"#,
            r#"{"agents":{"reviewer":{"model":"openai/override"}}}"#,
            r#"{"agent":{"reviewer":{"model":"openai/override"}}}"#,
        ] {
            std::fs::write(&path, conflict).unwrap();
            assert_eq!(preview().err(), Some(Code::OpencodeConflict), "{conflict}");
        }
        let unrelated = br#"{"disabled_providers":["sluice"],"agents":{"reviewer":{"description":"keep"},"other":{"model":"local-router/build"}}}"#;
        std::fs::write(&path, unrelated).unwrap();
        let (plan, _) = preview().unwrap();
        std::fs::write(&path, br#"{"agents":{"reviewer":{"model":"openai/late"}}}"#).unwrap();
        assert_eq!(
            publish_plan(&fixture.store, &plan),
            Err(Code::OpencodeConflict)
        );
        assert_eq!(fixture.baseline("3").value, value);
        std::fs::write(&path, unrelated).unwrap();
        let (plan, _) = preview().unwrap();
        publish_plan(&fixture.store, &plan).unwrap();
        assert_eq!(
            fixture.baseline("4").value["agents"]["reviewer"]["model"],
            "local-router/build"
        );
        assert_eq!(std::fs::read(&path).unwrap(), unrelated);
    }

    #[test]
    fn commit_refuses_a_default_override_changed_after_preview() {
        let edits = vec![ModelEdit {
            field: ModelField::Root,
            value: Some("openai/new".into()),
        }];
        let sibling = |fixture: &Fixture| fixture.path.with_file_name("opencode.jsonc");

        let fixture = Fixture::new("opencode.json", br#"{"theme":"dark"}"#);
        let baseline = read_baseline(&fixture.store, fixture.default_target(), "1".into()).unwrap();
        let (plan, _) = build_edit_plan(
            &baseline,
            "2".into(),
            "draft".into(),
            &edits,
            false,
            None,
            EntryOwnership::Proven,
        )
        .unwrap();
        assert!(plan.sibling.as_ref().unwrap().snapshot.is_none());
        std::fs::write(sibling(&fixture), br#"{"theme":"light"}"#).unwrap();
        assert_eq!(
            publish_plan(&fixture.store, &plan),
            Err(Code::OpencodeConflict)
        );
        assert_eq!(
            std::fs::read(&fixture.path).unwrap(),
            br#"{"theme":"dark"}"#
        );

        let fixture = Fixture::new("opencode.json", br#"{"theme":"dark"}"#);
        std::fs::write(sibling(&fixture), br#"{"theme":"light"}"#).unwrap();
        let baseline = read_baseline(&fixture.store, fixture.default_target(), "3".into()).unwrap();
        let (plan, _) = build_edit_plan(
            &baseline,
            "4".into(),
            "draft".into(),
            &edits,
            false,
            None,
            EntryOwnership::Proven,
        )
        .unwrap();
        assert!(plan.sibling.as_ref().unwrap().snapshot.is_some());
        std::fs::write(sibling(&fixture), br#"{"theme":"blue"}"#).unwrap();
        assert_eq!(
            publish_plan(&fixture.store, &plan),
            Err(Code::OpencodeConflict)
        );
        assert_eq!(
            std::fs::read(&fixture.path).unwrap(),
            br#"{"theme":"dark"}"#
        );

        // A sibling that gains a router entry after preview is refused even
        // though its bytes were allowed at preview time.
        std::fs::write(sibling(&fixture), br#"{"theme":"light"}"#).unwrap();
        let baseline = read_baseline(&fixture.store, fixture.default_target(), "5".into()).unwrap();
        let (plan, _) = build_edit_plan(
            &baseline,
            "6".into(),
            "draft".into(),
            &edits,
            false,
            None,
            EntryOwnership::Proven,
        )
        .unwrap();
        std::fs::write(
            sibling(&fixture),
            br#"{"providers":{"sluice":{"models":{}}}}"#,
        )
        .unwrap();
        assert_eq!(
            publish_plan(&fixture.store, &plan),
            Err(Code::OpencodeConflict)
        );

        // Preview itself refuses a sibling that already overrides the edited model.
        std::fs::write(sibling(&fixture), br#"{"model":"openai/override"}"#).unwrap();
        assert_eq!(
            build_edit_plan(
                &baseline,
                "7".into(),
                "draft".into(),
                &edits,
                false,
                None,
                EntryOwnership::Proven,
            )
            .err(),
            Some(Code::OpencodeConflict)
        );

        // Unrelated members do not block the write, and the sibling stays
        // byte-for-byte untouched.
        std::fs::write(sibling(&fixture), br#"{"theme":"light"}"#).unwrap();
        let sibling_bytes = std::fs::read(sibling(&fixture)).unwrap();
        let baseline = read_baseline(&fixture.store, fixture.default_target(), "8".into()).unwrap();
        let (plan, _) = build_edit_plan(
            &baseline,
            "9".into(),
            "draft".into(),
            &edits,
            false,
            None,
            EntryOwnership::Proven,
        )
        .unwrap();
        // The refused commits above stopped before creating a backup.
        assert!(std::fs::read_dir(fixture.path.parent().unwrap())
            .unwrap()
            .all(|entry| entry
                .unwrap()
                .path()
                .extension()
                .is_none_or(|extension| extension != "bak")));
        publish_plan(&fixture.store, &plan).unwrap();
        assert_eq!(std::fs::read(sibling(&fixture)).unwrap(), sibling_bytes);
        let saved = document::parse(&std::fs::read(&fixture.path).unwrap(), Format::Json)
            .unwrap()
            .value;
        assert_eq!(saved["model"], "openai/new");
    }

    #[test]
    fn review_regression_rejects_empty_unowned_router_in_each_map_and_default_override() {
        let results = [
            merge_provider(
                &json!({"providers":{"sluice":{}}}),
                &provider(),
                Version::V2,
                EntryOwnership::Absent,
            )
            .err(),
            merge_provider(
                &json!({"provider":{"sluice":{}}}),
                &provider(),
                Version::V2,
                EntryOwnership::Absent,
            )
            .err(),
            check_sibling_config(&json!({"providers":{"sluice":{}}})).err(),
        ];
        assert_eq!(results, [Some(Code::OpencodeConflict); 3]);
    }

    #[test]
    fn review_regression_partial_update_cannot_prove_replaced_endpoint_or_key() {
        let fixture = Fixture::new("opencode.json", b"");
        let sync = |provider: Value| {
            let baseline = fixture.baseline("1");
            let ownership = entry_ownership(&fixture.store, &baseline, Version::V2).unwrap();
            let binding = RouteBinding {
                paths: fixture.store.core_paths().unwrap(),
                settings: baseline.settings.clone(),
                generation: Value::Null,
                provider,
                routes: BTreeSet::from(["build".into()]),
            };
            let (plan, _) = build_edit_plan(
                &baseline,
                "2".into(),
                "draft".into(),
                &[],
                true,
                Some(&binding),
                ownership,
            )
            .unwrap();
            publish_plan(&fixture.store, &plan).unwrap();
        };
        sync(provider());
        let mut renamed = provider();
        renamed["models"]["build"]["name"] = json!("renamed");
        sync(renamed);
        let saved = fixture.baseline("3");
        assert_eq!(
            entry_ownership(&fixture.store, &saved, Version::V2),
            Ok(EntryOwnership::Proven)
        );
        for (field, replaced) in [
            ("baseURL", "http://127.0.0.1:19003/v1"),
            ("apiKey", "SYNTHETIC_CHANGED_KEY"),
        ] {
            let mut changed = saved.clone();
            changed.value["providers"]["sluice"]["settings"][field] = json!(replaced);
            assert_eq!(
                entry_ownership(&fixture.store, &changed, Version::V2),
                Ok(EntryOwnership::Absent),
                "{field}"
            );
        }
    }

    #[test]
    fn review_regression_provider_write_keeps_legacy_variants_and_references() {
        for (key, legacy) in [
            (
                "provider",
                json!({"npm":"@ai-sdk/openai-compatible", "options":{"baseURL":"http://127.0.0.1:1/v1", "apiKey":"old"}, "models":{"build":{"variants":{"high":{"reasoningEffort":"high"}}}}}),
            ),
            (
                "providers",
                json!({"package":PACKAGE, "settings":{"baseURL":"http://127.0.0.1:1/v1", "apiKey":"old"}, "models":{"build":{"variants":[{"id":"high","body":{"temperature":0.2}}]}}}),
            ),
        ] {
            let mut current = json!({"agents":{"coder":{"model":"local-router/build#high"}}, "small_model":"local-router/build"});
            current[key] = json!({"local-router":legacy});
            let legacy_before = current[key]["local-router"].clone();
            let raw = serde_json::to_vec(&current).unwrap();
            let changes =
                merge_provider(&current, &provider(), Version::V2, EntryOwnership::Absent).unwrap();
            let next = super::super::apply_merged(&raw, Format::Json, &changes).unwrap();
            let saved: Value = serde_json::from_slice(&next).unwrap();
            assert_eq!(saved["agents"]["coder"]["model"], "local-router/build#high");
            assert_eq!(saved["small_model"], "local-router/build");
            assert_eq!(
                saved["providers"]["sluice"]["settings"]["baseURL"],
                "http://127.0.0.1:19002/v1"
            );
            assert_eq!(
                saved["providers"]["sluice"]["settings"]["apiKey"],
                "{file:/fixture/state/data-token}"
            );
            // Variant definitions stay with the legacy entry; nothing is
            // copied into the freshly written canonical provider.
            assert!(saved["providers"]["sluice"]["models"]["build"]
                .get("variants")
                .is_none());
            assert_eq!(saved[key]["local-router"], legacy_before);

            // Even a legacy variant that overrides the provider connection
            // cannot block adding the canonical entry, because no reference is
            // migrated and the legacy bytes are never inspected as a target.
            let mut conflicting = current;
            let variants = &mut conflicting[key]["local-router"]["models"]["build"]["variants"];
            if key == "provider" {
                variants["high"]["baseURL"] = json!("https://example.invalid/v1");
            } else {
                variants[0]["settings"] = json!({"apiKey": "SYNTHETIC_VARIANT_KEY"});
            }
            let conflicting_legacy = conflicting[key]["local-router"].clone();
            let changes = merge_provider(
                &conflicting,
                &provider(),
                Version::V2,
                EntryOwnership::Absent,
            )
            .unwrap();
            let raw = serde_json::to_vec(&conflicting).unwrap();
            let next = super::super::apply_merged(&raw, Format::Json, &changes).unwrap();
            let saved: Value = serde_json::from_slice(&next).unwrap();
            assert_eq!(saved[key]["local-router"], conflicting_legacy);
            assert_eq!(saved["agents"]["coder"]["model"], "local-router/build#high");
        }
    }

    #[test]
    fn review_regression_first_default_write_journals_actual_directory_and_keeps_later_edit() {
        let fixture = Fixture::new("opencode.json", b"");
        let mut target = fixture.default_target();
        target.path = fixture
            .path
            .parent()
            .unwrap()
            .join("new/config/opencode.json");
        let baseline = read_baseline(&fixture.store, target.clone(), "1".into()).unwrap();
        let (plan, _) = build_edit_plan(
            &baseline,
            "2".into(),
            "draft".into(),
            &[ModelEdit {
                field: ModelField::Root,
                value: Some("openai/new".into()),
            }],
            false,
            None,
            EntryOwnership::Absent,
        )
        .unwrap();
        assert!(!target.path.parent().unwrap().exists());

        let redirect = fixture.path.parent().unwrap().join("new");
        std::os::unix::fs::symlink(fixture.root.path(), &redirect).unwrap();
        assert!(publish_plan(&fixture.store, &plan).is_err());
        assert!(!fixture.root.path().join("config/opencode.json").exists());
        std::fs::remove_file(redirect).unwrap();

        let id = publish_plan(&fixture.store, &plan).unwrap();
        let mut saved: Value =
            serde_json::from_slice(&std::fs::read(&target.path).unwrap()).unwrap();
        saved["theme"] = json!("dark");
        std::fs::write(&target.path, serde_json::to_vec(&saved).unwrap()).unwrap();
        let (restored, _) = undo_via_editor(&fixture.store, &target, &id).unwrap();
        let restored: Value = serde_json::from_slice(&restored).unwrap();
        assert_eq!(restored["theme"], "dark");
        assert!(restored.get("model").is_none());
    }

    #[test]
    fn provider_path_write_undo_keeps_an_unrelated_later_edit() {
        for (version, generated) in [(Version::V1, provider_v1()), (Version::V2, provider())] {
            let key = version.providers();
            let fixture = Fixture::new("opencode.json", b"");
            let old = super::super::read(&fixture.path).unwrap();
            let (next, fields, lines) = super::super::provider_preview(
                old.as_ref(),
                &generated,
                version,
                key,
                Format::Json,
                EntryOwnership::Absent,
            )
            .unwrap();
            let directory = Directory::open(fixture.path.parent().unwrap())
                .unwrap()
                .identity()
                .unwrap();
            let plan = ProviderPlan {
                target: fixture.target(),
                original: old,
                directory,
                missing_parent: false,
                next,
                fields,
                provider: generated,
                version,
                ownership: EntryOwnership::Absent,
                sibling: None,
            };
            let id = publish_provider(&fixture.store, plan).unwrap();
            let written = std::fs::read(&fixture.path).unwrap();
            let parsed = document::parse(&written, Format::Json).unwrap().value;
            assert_eq!(parsed["$schema"], SCHEMA_URL);
            assert!(parsed[key]["sluice"].is_object());
            assert!(lines.iter().any(|line| line.contains("sluice")));

            let later = document::apply(
                &written,
                Format::Json,
                &[FieldChange {
                    path: vec!["theme".into()],
                    value: Some(json!("dark")),
                }],
            )
            .unwrap();
            std::fs::write(&fixture.path, &later).unwrap();

            let (raw, stamp) = super::super::read(&fixture.path).unwrap().unwrap();
            let current = undo::reconcile(
                &fixture.store,
                &fixture.path,
                &directory,
                Some(&raw),
                Some(&stamp),
            )
            .unwrap();
            assert_eq!(current.as_deref(), Some(id.as_str()), "{version:?}");

            let (restored, undo_preview) =
                undo_via_editor(&fixture.store, &fixture.target(), &id).unwrap();
            let parsed = document::parse(&restored, Format::Json).unwrap().value;
            assert_eq!(parsed, json!({"theme": "dark"}), "{version:?}");
            assert_eq!(std::fs::read(&fixture.path).unwrap(), restored);
            assert!(
                undo_preview.iter().any(|line| line.contains("sluice")),
                "{version:?}"
            );
        }
    }

    #[test]
    fn auto_preview_authorizes_one_binding_without_rewriting_the_file() {
        let fixture = Fixture::new(
            "opencode.jsonc",
            br#"{
  "agents": {
    "reviewer": {"mode": "subagent", "model": "sluice/build#high"}
  },
  "providers": {
    "sluice": {
      "models": {"build": {"variants": [{"id": "high"}]}}
    }
  }
}
"#,
        );
        let baseline = fixture.baseline("1");
        let auto = AutoEdit {
            field: ModelField::Agent {
                agent_id: "reviewer".into(),
            },
            router: "sluice/build#high".into(),
            fallback: "openai/gpt-6.2-sol#xhigh-low".into(),
        };
        let (plan, preview) = build_edit_plan_ext(
            &baseline,
            "2".into(),
            "draft".into(),
            &[],
            false,
            None,
            EntryOwnership::Proven,
            &[auto],
            &[],
        )
        .unwrap();
        assert!(plan.fields.is_empty());
        assert_eq!(plan.next, baseline.raw.clone().unwrap());
        assert_eq!(
            plan.auto,
            vec![AutoBinding {
                agent_id: "reviewer".into(),
                before: Some("sluice/build#high".into()),
                router: "sluice/build#high".into(),
                fallback: "openai/gpt-6.2-sol#xhigh-low".into(),
            }]
        );
        assert!(preview.lines.iter().any(|line| line.contains("自动")));
        assert_eq!(
            publish_config_edit(
                &fixture.store,
                &mut super::super::PlanState::default(),
                &plan
            ),
            Ok(None)
        );
        assert_eq!(read_target(&fixture.path).unwrap().stamp, baseline.stamp);
        let settings: Value = serde_json::from_slice(
            &std::fs::read(
                fixture
                    .store
                    .app_config_dir()
                    .join("gui-opencode-quota.json"),
            )
            .unwrap(),
        )
        .unwrap();
        let record = &settings["files"][fixture.path.to_str().unwrap()]["agents"]["reviewer"];
        assert_eq!(record["fallback_model"], "openai/gpt-6.2-sol#xhigh-low");
        assert!(record.get("arming").is_none());

        let wrong = AutoEdit {
            field: ModelField::Agent {
                agent_id: "reviewer".into(),
            },
            router: "sluice/build".into(),
            fallback: "openai/gpt-6.2-sol".into(),
        };
        assert_eq!(
            build_edit_plan_ext(
                &baseline,
                "3".into(),
                "draft".into(),
                &[],
                false,
                None,
                EntryOwnership::Proven,
                &[wrong],
                &[],
            )
            .unwrap_err(),
            Code::OpencodeUnsupported
        );
    }

    #[test]
    fn auto_preview_rejects_a_v1_fallback_that_would_change_the_variant_member() {
        let fixture = Fixture::new(
            "opencode.jsonc",
            br#"{
  "agent": {
    "reviewer": {"mode": "subagent", "model": "local-router/review", "variant": "high"}
  },
  "provider": {
    "local-router": {
      "npm": "@ai-sdk/openai-compatible",
      "models": {"review": {"variants": {"high": {}}}}
    }
  }
}
"#,
        );
        let baseline = fixture.baseline("1");
        let fallback = |value: &str| AutoEdit {
            field: ModelField::Agent {
                agent_id: "reviewer".into(),
            },
            router: "local-router/review#high".into(),
            fallback: value.into(),
        };
        assert_eq!(
            build_edit_plan_ext(
                &baseline,
                "2".into(),
                "draft".into(),
                &[],
                false,
                None,
                EntryOwnership::Proven,
                &[fallback("openai/gpt-6.2-sol")],
                &[],
            )
            .unwrap_err(),
            Code::OpencodeUnsupported
        );
        let (plan, _) = build_edit_plan_ext(
            &baseline,
            "3".into(),
            "draft".into(),
            &[],
            false,
            None,
            EntryOwnership::Proven,
            &[fallback("openai/gpt-6.2-sol#high")],
            &[],
        )
        .unwrap();
        assert!(plan.fields.is_empty());
        assert_eq!(plan.auto[0].fallback, "openai/gpt-6.2-sol#high");
    }
    fn quota_fixture() -> Fixture {
        let raw = serde_json::to_vec(&json!({
            "model": "openai/old",
            "agents": {"reviewer": {"mode": "subagent", "model": "sluice/build#high"}},
            "providers": {
                "sluice": {
                    "settings": {
                        "baseURL": "http://127.0.0.1:19003/v1",
                        "apiKey": "{file:/fixture/state/data-token}"
                    },
                    "headers": {"X-ModelRouter-Client": "opencode"},
                    "models": {"build": {"variants": [{"id": "high"}]}}
                }
            }
        }))
        .unwrap();
        Fixture::new("opencode.jsonc", &raw)
    }

    fn quota_proof() -> QuotaRouterTarget<'static> {
        QuotaRouterTarget {
            model: "sluice/build#high",
            data_addr: "127.0.0.1:19003",
            state_dir: Path::new("/fixture/state"),
        }
    }

    #[test]
    fn automatic_router_target_rejects_a_redirected_base_url_or_variant() {
        let fixture = quota_fixture();
        let target = fixture.target();
        let mut value = fixture.baseline("1").value;
        assert!(quota_verify_router_target(&value, "reviewer", &quota_proof()).is_ok());
        value["providers"]["sluice"]["settings"]["baseURL"] = json!("http://127.0.0.1:19004/v1");
        std::fs::write(&fixture.path, serde_json::to_vec(&value).unwrap()).unwrap();
        // The earlier proof was good, but the baseline used for CAS must reject
        // this baseURL-only edit made after proof and before preparation.
        assert!(matches!(
            quota_switch(
                &fixture.store,
                &mut super::super::PlanState::default(),
                target.clone(),
                "reviewer",
                &quota_proof(),
                "openai/gpt"
            ),
            Err(QuotaSwitchFailure::NotPublished(Code::OpencodeConflict))
        ));
        assert_eq!(
            std::fs::read(&fixture.path).unwrap(),
            serde_json::to_vec(&value).unwrap()
        );
        assert_eq!(
            quota_verify_router_target(&value, "reviewer", &quota_proof()),
            Err(Code::OpencodeConflict)
        );
        value["providers"]["sluice"]["settings"]["baseURL"] = json!("http://127.0.0.1:19003/v1");
        value["providers"]["sluice"]["models"]["build"]["variants"] = json!([]);
        std::fs::write(&fixture.path, serde_json::to_vec(&value).unwrap()).unwrap();
        assert_eq!(
            quota_verify_router_target(&value, "reviewer", &quota_proof()),
            Err(Code::OpencodeConflict)
        );
    }

    #[test]
    fn quota_cas_conflict_can_retry_with_fresh_file_and_no_orphaned_undo() {
        let fixture = quota_fixture();
        let mut plans = super::super::PlanState::default();
        let mut external = fixture.baseline("1").value;
        external["model"] = json!("openai/external");
        let external_bytes = serde_json::to_vec(&external).unwrap();
        let path = fixture.path.clone();
        let new_bytes = external_bytes.clone();
        arm_before_publish(Box::new(move || std::fs::write(path, new_bytes).unwrap()));
        let attempt = |plans: &mut super::super::PlanState| {
            quota_switch(
                &fixture.store,
                plans,
                fixture.target(),
                "reviewer",
                &quota_proof(),
                "openai/gpt",
            )
        };
        assert_eq!(
            attempt(&mut plans).unwrap_err(),
            QuotaSwitchFailure::NotPublished(Code::OpencodeConflict)
        );
        assert_eq!(std::fs::read(&fixture.path).unwrap(), external_bytes);
        let result = attempt(&mut plans).unwrap();
        let baseline = fixture.baseline("2");
        external["agents"]["reviewer"]["model"] = json!("openai/gpt");
        assert_eq!(baseline.value, external);
        assert_eq!(
            undo::reconcile(
                &fixture.store,
                &fixture.path,
                &baseline.directory,
                baseline.raw.as_deref(),
                baseline.stamp.as_ref()
            ),
            Ok(Some(result.undo_id))
        );
    }

    #[test]
    fn model_preserving_opt_in_drops_only_staged_settings_on_confirmed_conflict() {
        let fixture = quota_fixture();
        let baseline = fixture.baseline("1");
        let binding = |fallback: &str| AutoEdit {
            field: ModelField::Agent {
                agent_id: "reviewer".into(),
            },
            router: quota_proof().model.into(),
            fallback: fallback.into(),
        };
        let plan = |edits: &[ModelEdit], fallback: &str| {
            build_edit_plan_ext(
                &baseline,
                "2".into(),
                "draft".into(),
                edits,
                false,
                None,
                EntryOwnership::Proven,
                &[binding(fallback)],
                &[],
            )
            .unwrap()
            .0
        };
        let mut plans = super::super::PlanState::default();
        let settings_path = fixture
            .store
            .app_config_dir()
            .join("gui-opencode-quota.json");
        assert_eq!(
            publish_config_edit(&fixture.store, &mut plans, &plan(&[], "openai/previous")),
            Ok(None)
        );
        let previous = std::fs::read(&settings_path).unwrap();

        let edits = [ModelEdit {
            field: ModelField::Root,
            value: Some("openai/other".into()),
        }];
        let combined = plan(&edits, "openai/new");
        let mut external = baseline.value.clone();
        external["model"] = json!("openai/external");
        let bytes = serde_json::to_vec(&external).unwrap();
        let external_bytes = bytes.clone();
        let path = fixture.path.clone();
        arm_before_publish(Box::new(move || std::fs::write(path, bytes).unwrap()));
        assert_eq!(
            publish_config_edit(&fixture.store, &mut plans, &combined),
            Err(Code::OpencodeConflict)
        );
        assert_eq!(std::fs::read(&settings_path).unwrap(), previous);
        assert_eq!(std::fs::read(&fixture.path).unwrap(), external_bytes);
        // A stale preflight must also leave the previous binding intact.
        assert_eq!(
            publish_config_edit(&fixture.store, &mut plans, &combined),
            Err(Code::OpencodeConflict)
        );
        assert_eq!(std::fs::read(&settings_path).unwrap(), previous);
    }

    #[test]
    fn model_preserving_opt_in_keeps_uncertain_transaction_on_post_publish_drift() {
        let fixture = quota_fixture();
        let baseline = fixture.baseline("1");
        let (plan, _) = build_edit_plan_ext(
            &baseline,
            "2".into(),
            "draft".into(),
            &[ModelEdit {
                field: ModelField::Root,
                value: Some("openai/new".into()),
            }],
            false,
            None,
            EntryOwnership::Proven,
            &[AutoEdit {
                field: ModelField::Agent {
                    agent_id: "reviewer".into(),
                },
                router: quota_proof().model.into(),
                fallback: "openai/gpt".into(),
            }],
            &[],
        )
        .unwrap();
        arm_after_publish_mutation(baseline.raw.clone().unwrap());
        assert_eq!(
            publish_config_edit(
                &fixture.store,
                &mut super::super::PlanState::default(),
                &plan
            ),
            Err(Code::OpencodeRecoveryRequired)
        );
        let settings: Value = serde_json::from_slice(
            &std::fs::read(
                fixture
                    .store
                    .app_config_dir()
                    .join("gui-opencode-quota.json"),
            )
            .unwrap(),
        )
        .unwrap();
        let record = &settings["files"][fixture.path.to_str().unwrap()]["agents"]["reviewer"];
        assert!(record.get("router_model").is_none());
        assert_eq!(record["arming"]["router"], quota_proof().model);
        assert_eq!(fixture.baseline("3").value, baseline.value);
    }

    #[test]
    fn core_routes_use_the_filtered_integrate_fragment_models() {
        let v2 = json!({
            "providers": {"sluice": {"models": {"build": {}, "chat": {}}}}
        });
        assert_eq!(
            routes_from_fragment(&v2.to_string()).unwrap(),
            BTreeSet::from(["build".into(), "chat".into()])
        );
        let v1 = json!({
            "provider": {"sluice": {"models": {"build": {}}}}
        });
        assert_eq!(
            routes_from_fragment(&v1.to_string()).unwrap(),
            BTreeSet::from(["build".into()])
        );
        assert_eq!(
            routes_from_fragment(r#"{"providers":{"sluice":{"models":{"bad route":{}}}}}"#),
            None
        );
    }

    #[test]
    fn visible_snapshot_checks_ignore_extra_endpoints() {
        let live = json!({
            "endpoints": [
                {
                    "id": "build",
                    "context_limit": 200000,
                    "output_limit": 100000,
                    "capabilities": {"tools": true, "images": true, "reasoning": true}
                },
                {
                    "id": "decide",
                    "context_limit": 1000,
                    "output_limit": 100,
                    "capabilities": {"tools": false, "images": false, "reasoning": false}
                }
            ]
        });
        assert_eq!(check_limits(&provider(), &live), Ok(()));
        assert_eq!(check_capabilities(&provider(), Version::V2, &live), Ok(()));
        let missing = json!({"endpoints": [{
            "id": "other",
            "context_limit": 200000,
            "output_limit": 100000,
            "capabilities": {"tools": true, "images": true, "reasoning": true}
        }]});
        assert_eq!(
            check_limits(&provider(), &missing),
            Err(Code::ConfigInvalid)
        );
        assert_eq!(
            check_capabilities(&provider(), Version::V2, &missing),
            Err(Code::ConfigInvalid)
        );
    }
}
