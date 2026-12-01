use super::editor::{self, AutoBinding};
use super::{Plans, Target};
use crate::error::Code;
use crate::paths::CorePaths;
use crate::services;
use crate::settings::SettingsStore;
use serde::{Deserialize, Serialize};
use serde_json::{json, Value};
use std::{
    collections::{BTreeMap, BTreeSet},
    fs,
    io::{Read, Write},
    os::unix::fs::PermissionsExt,
    path::Path,
    sync::{Arc, Mutex},
    time::{SystemTime, UNIX_EPOCH},
};
use tauri::Manager;

const FILE: &str = "gui-opencode-quota.json";
const LIMIT: usize = 256 * 1024;
const VERSION: u32 = 2;
const MAX_FILES: usize = 32;
const MAX_AGENTS: usize = 256;
const MAX_TEXT: usize = 512;
const MAX_CANDIDATES: usize = 64;

static LOCK: Mutex<()> = Mutex::new(());

#[derive(Clone, Debug, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
struct StoredQuota {
    #[serde(default = "version")]
    version: u32,
    #[serde(default)]
    files: BTreeMap<String, StoredFile>,
}

fn version() -> u32 {
    VERSION
}

#[derive(Clone, Debug, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
struct StoredFile {
    #[serde(default)]
    agents: BTreeMap<String, StoredAgent>,
}

#[derive(Clone, Debug, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
struct StoredAgent {
    #[serde(default, skip_serializing_if = "Option::is_none")]
    router_model: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    fallback_model: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    last_subscription: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    freeze: Option<StoredFreeze>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    arming: Option<StoredArming>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pending: Option<StoredPending>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    active: Option<StoredActive>,
    #[serde(default)]
    latched: bool,
    #[serde(default)]
    needs_check: bool,
}

#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
struct StoredFreeze {
    core_pid: u32,
    core_started_at: u64,
    server_epoch: String,
    config_revision: String,
    route: String,
    candidates: Vec<StoredCandidate>,
}

#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
struct StoredCandidate {
    provider: String,
    model: String,
    credential_source: String,
    base_url: String,
}

#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
struct StoredArming {
    #[serde(default, skip_serializing_if = "Option::is_none")]
    before: Option<String>,
    router: String,
    fallback: String,
}

#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
struct StoredPending {
    before: String,
    after: String,
    started_at: u64,
}

#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
struct StoredActive {
    before: String,
    after: String,
    switched_at: u64,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    undo_id: Option<String>,
    #[serde(default)]
    recovered: bool,
}

#[derive(Clone, Debug, PartialEq, Eq)]
struct CoreKey {
    pid: u32,
    started_at: u64,
    epoch: String,
    revision: String,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
enum Verdict {
    Frozen,
    Available,
    Unknown,
}

impl Verdict {
    fn wire(self) -> &'static str {
        match self {
            Self::Frozen => "frozen",
            Self::Available => "available",
            Self::Unknown => "unknown",
        }
    }
}

#[derive(Clone, Debug, Default)]
struct RouteEvidence {
    route: String,
    verdict: Option<Verdict>,
    core: Option<CoreKey>,
    actual: Vec<StoredCandidate>,
    open: Vec<StoredCandidate>,
}

#[derive(Clone, Debug, Serialize)]
pub struct QuotaTarget {
    path: std::path::PathBuf,
    chosen: bool,
    missing: bool,
    generation: String,
}

#[derive(Clone, Debug, Serialize)]
pub struct QuotaAgent {
    agent_id: String,
    current_model: Option<String>,
    armed: bool,
    router_model: Option<String>,
    fallback_model: Option<String>,
    switched_to: Option<String>,
    switched_at: Option<u64>,
    last_subscription: Option<String>,
    verdict: &'static str,
    recovery: &'static str,
    latched: bool,
    needs_check: bool,
}

#[derive(Clone, Debug, Serialize)]
pub struct QuotaState {
    target: QuotaTarget,
    agents: Vec<QuotaAgent>,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq, Serialize)]
#[serde(rename_all = "snake_case")]
pub enum SwitchOutcome {
    Switched,
    NotFrozen,
    NotArmed,
    AlreadyProcessing,
    Blocked,
    Changed,
    Unavailable,
}

#[derive(Clone, Debug, Serialize)]
pub struct SwitchResult {
    outcome: SwitchOutcome,
    record_saved: bool,
    projection: Option<editor::ConfigProjection>,
    state: QuotaState,
}

#[derive(Clone, Debug, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct RememberAgent {
    agent_id: String,
    model: String,
}

fn target_view(target: &Target) -> QuotaTarget {
    QuotaTarget {
        path: target.path.clone(),
        chosen: target.chosen,
        missing: target.missing,
        generation: target.generation.clone(),
    }
}

fn path_key(path: &Path) -> Option<String> {
    let text = path.to_str()?;
    crate::settings::valid_opencode_target_text(text).then(|| text.to_owned())
}

pub(super) fn now_ms() -> Result<u64, Code> {
    SystemTime::now()
        .duration_since(UNIX_EPOCH)
        .map_err(|_| Code::Io)?
        .as_millis()
        .try_into()
        .map_err(|_| Code::Io)
}

fn read_quota(store: &SettingsStore) -> Result<StoredQuota, Code> {
    let path = store.app_config_dir().join(FILE);
    let file = match crate::paths::open_private(&path) {
        Ok(file) => file,
        Err(error) if error.kind() == std::io::ErrorKind::NotFound => {
            return Ok(StoredQuota {
                version: VERSION,
                files: BTreeMap::new(),
            })
        }
        Err(_) => return Err(Code::SettingsInvalid),
    };
    let mut raw = Vec::new();
    file.take((LIMIT + 1) as u64)
        .read_to_end(&mut raw)
        .map_err(|_| Code::SettingsInvalid)?;
    if raw.len() > LIMIT {
        return Err(Code::SettingsInvalid);
    }
    let quota: StoredQuota = serde_json::from_slice(&raw).map_err(|_| Code::SettingsInvalid)?;
    validate(&quota)?;
    Ok(quota)
}

fn write_quota(store: &SettingsStore, quota: &StoredQuota) -> Result<(), Code> {
    let path = store.app_config_dir().join(FILE);
    let parent = path.parent().ok_or(Code::SettingsInvalid)?;
    fs::create_dir_all(parent).map_err(|_| Code::Io)?;
    let raw = serde_json::to_vec(quota).map_err(|_| Code::SettingsInvalid)?;
    if raw.len() > LIMIT {
        return Err(Code::TooLarge);
    }
    let mut temp = tempfile::NamedTempFile::new_in(parent).map_err(|_| Code::Io)?;
    temp.as_file()
        .set_permissions(fs::Permissions::from_mode(0o600))
        .map_err(|_| Code::Io)?;
    temp.write_all(&raw).map_err(|_| Code::Io)?;
    temp.as_file().sync_all().map_err(|_| Code::Io)?;
    temp.persist(&path).map_err(|_| Code::Io)?;
    Ok(())
}

fn with_quota<T>(
    store: &SettingsStore,
    update: impl FnOnce(&mut StoredQuota) -> Result<T, Code>,
) -> Result<T, Code> {
    let _lock = LOCK.lock().map_err(|_| Code::Io)?;
    let mut quota = read_quota(store)?;
    let before = quota.clone();
    let value = update(&mut quota)?;
    if quota != before {
        validate(&quota)?;
        write_quota(store, &quota)?;
    }
    Ok(value)
}

fn validate_ref(value: &str, opencode: bool) -> bool {
    if opencode {
        editor::quota_is_opencode_ref(value)
    } else {
        editor::quota_is_router_ref(value)
    }
}

fn validate(quota: &StoredQuota) -> Result<(), Code> {
    if quota.version != VERSION || quota.files.len() > MAX_FILES {
        return Err(Code::SettingsInvalid);
    }
    for (path, file) in &quota.files {
        if !crate::settings::valid_opencode_target_text(path) || file.agents.len() > MAX_AGENTS {
            return Err(Code::SettingsInvalid);
        }
        for (id, agent) in &file.agents {
            if !editor::quota_valid_agent_id(id) {
                return Err(Code::SettingsInvalid);
            }
            if agent.router_model.is_some() != agent.fallback_model.is_some()
                || agent
                    .router_model
                    .as_deref()
                    .is_some_and(|value| !validate_ref(value, false))
                || agent
                    .fallback_model
                    .as_deref()
                    .is_some_and(|value| !validate_ref(value, true))
                || agent
                    .last_subscription
                    .as_deref()
                    .is_some_and(|value| !validate_ref(value, true))
            {
                return Err(Code::SettingsInvalid);
            }
            if let Some(arming) = &agent.arming {
                if !validate_ref(&arming.router, false)
                    || !validate_ref(&arming.fallback, true)
                    || arming.before.as_deref().is_some_and(|value| {
                        !validate_ref(value, true) && !validate_ref(value, false)
                    })
                {
                    return Err(Code::SettingsInvalid);
                }
            }
            if let Some(freeze) = &agent.freeze {
                if freeze.core_pid == 0
                    || freeze.core_started_at == 0
                    || freeze.server_epoch.is_empty()
                    || freeze.config_revision.is_empty()
                    || freeze.candidates.len() > MAX_CANDIDATES
                    || !crate::control::slug(&freeze.route)
                {
                    return Err(Code::SettingsInvalid);
                }
                validate_candidates(&freeze.candidates)?;
            }
            if let Some(pending) = &agent.pending {
                if !validate_ref(&pending.before, false)
                    || !validate_ref(&pending.after, true)
                    || pending.started_at == 0
                    || pending.before == pending.after
                {
                    return Err(Code::SettingsInvalid);
                }
            }
            if let Some(active) = &agent.active {
                if !validate_ref(&active.before, false)
                    || !validate_ref(&active.after, true)
                    || active.before == active.after
                    || active.switched_at == 0
                    || active
                        .undo_id
                        .as_deref()
                        .is_some_and(|value| !value.bytes().all(|b| b.is_ascii_digit()))
                {
                    return Err(Code::SettingsInvalid);
                }
            }
            if agent.active.is_some() && agent.freeze.is_none() {
                return Err(Code::SettingsInvalid);
            }
            for text in [
                &agent.router_model,
                &agent.fallback_model,
                &agent.last_subscription,
            ]
            .into_iter()
            .flatten()
            {
                if text.len() > MAX_TEXT || text.chars().any(char::is_control) {
                    return Err(Code::SettingsInvalid);
                }
            }
        }
    }
    Ok(())
}

fn validate_candidates(candidates: &[StoredCandidate]) -> Result<(), Code> {
    for candidate in candidates {
        if !editor::quota_valid_model_ref_for_provider(&candidate.provider)
            || !editor::quota_valid_model_component(&candidate.model)
            || candidate.model.len() > 64
            || candidate.credential_source.len() > 32
            || candidate.base_url.len() > 2048
            || candidate.base_url.chars().any(char::is_control)
        {
            return Err(Code::SettingsInvalid);
        }
    }
    Ok(())
}

fn candidate(snapshot: &Value, provider: &str, model: &str) -> Option<StoredCandidate> {
    let providers = snapshot.get("providers")?.as_array()?;
    let row = providers
        .iter()
        .find(|row| row.get("id").and_then(Value::as_str) == Some(provider))?;
    let models = row.get("models")?.as_array()?;
    if !models
        .iter()
        .any(|item| item.get("id").and_then(Value::as_str) == Some(model))
    {
        return None;
    }
    let credential_source = row.get("credential_source")?.as_str()?.to_owned();
    let base_url = row.get("base_url")?.as_str()?.to_owned();
    Some(StoredCandidate {
        provider: provider.to_owned(),
        model: model.to_owned(),
        credential_source,
        base_url,
    })
}

fn candidate_key(candidate: &StoredCandidate) -> String {
    format!(
        "{}\0{}\0{}\0{}",
        candidate.provider, candidate.model, candidate.credential_source, candidate.base_url
    )
}

fn same_candidates(left: &[StoredCandidate], right: &[StoredCandidate]) -> bool {
    if left.len() != right.len() {
        return false;
    }
    let left: BTreeSet<String> = left.iter().map(candidate_key).collect();
    let right: BTreeSet<String> = right.iter().map(candidate_key).collect();
    left == right
}

fn add_candidate(out: &mut Vec<StoredCandidate>, candidate: StoredCandidate) {
    if !out
        .iter()
        .any(|item| item.provider == candidate.provider && item.model == candidate.model)
    {
        out.push(candidate);
    }
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
enum Horizon {
    Open,
    Frozen,
    Unknown,
}

fn rfc3339_nanos(value: &str) -> Option<i128> {
    let bytes = value.as_bytes();
    if bytes.len() < 20 || bytes[4] != b'-' || bytes[7] != b'-' || bytes[10] != b'T' {
        return None;
    }
    let year: i64 = value.get(0..4)?.parse().ok()?;
    let month: i64 = value.get(5..7)?.parse().ok()?;
    let day: i64 = value.get(8..10)?.parse().ok()?;
    let hour: i64 = value.get(11..13)?.parse().ok()?;
    let minute: i64 = value.get(14..16)?.parse().ok()?;
    let second: i64 = value.get(17..19)?.parse().ok()?;
    if !(1..=12).contains(&month)
        || !(1..=31).contains(&day)
        || hour > 23
        || minute > 59
        || second > 60
    {
        return None;
    }
    let mut index = 19;
    let mut nanos: i128 = 0;
    if bytes.get(index) == Some(&b'.') {
        index += 1;
        let start = index;
        while index < bytes.len() && bytes[index].is_ascii_digit() && index - start < 9 {
            nanos = nanos * 10 + i128::from(bytes[index] - b'0');
            index += 1;
        }
        let count = index - start;
        if count == 0 {
            return None;
        }
        for _ in count..9 {
            nanos *= 10;
        }
    }
    let offset = match bytes.get(index) {
        Some(b'Z') | Some(b'z') => 0,
        Some(sign @ (b'+' | b'-')) => {
            let sign = if *sign == b'-' { -1 } else { 1 };
            let hours: i64 = value.get(index + 1..index + 3)?.parse().ok()?;
            let minutes: i64 = value.get(index + 4..index + 6)?.parse().ok()?;
            if value.as_bytes().get(index + 3) != Some(&b':') || hours > 23 || minutes > 59 {
                return None;
            }
            sign * (hours * 3600 + minutes * 60)
        }
        _ => return None,
    };
    let days = days_from_civil(year, month, day);
    let seconds = days * 86_400 + hour * 3_600 + minute * 60 + second - offset;
    Some(i128::from(seconds) * 1_000_000_000 + nanos)
}

fn days_from_civil(year: i64, month: i64, day: i64) -> i64 {
    let year = if month <= 2 { year - 1 } else { year };
    let era = if year >= 0 { year } else { year - 399 } / 400;
    let yoe = year - era * 400;
    let month = month + if month > 2 { -3 } else { 9 };
    let doy = (153 * month + 2) / 5 + day - 1;
    let doe = yoe * 365 + yoe / 4 - yoe / 100 + doy;
    era * 146_097 + doe - 719_468
}

fn horizon(snapshot: &Value, provider: &str) -> Horizon {
    let Some(providers) = snapshot.get("providers").and_then(Value::as_array) else {
        return Horizon::Unknown;
    };
    let Some(row) = providers
        .iter()
        .find(|row| row.get("id").and_then(Value::as_str) == Some(provider))
    else {
        return Horizon::Unknown;
    };
    match row.get("quota_frozen_until") {
        None | Some(Value::Null) => Horizon::Open,
        Some(Value::String(value)) if !value.is_empty() => {
            let Some(at) = rfc3339_nanos(value) else {
                return Horizon::Unknown;
            };
            let Some(now) = snapshot
                .get("generated_at")
                .and_then(Value::as_str)
                .and_then(rfc3339_nanos)
            else {
                return Horizon::Unknown;
            };
            if at > now {
                Horizon::Frozen
            } else {
                Horizon::Unknown
            }
        }
        _ => Horizon::Unknown,
    }
}

fn core_key(snapshot: &Value) -> Option<CoreKey> {
    let core = snapshot.get("core")?;
    let pid = core
        .get("pid")
        .and_then(Value::as_u64)
        .and_then(|value| u32::try_from(value).ok())?;
    let started_at = core.get("started_at")?.as_u64()?;
    if pid == 0 || started_at == 0 {
        return None;
    }
    let epoch = snapshot.get("server_epoch")?.as_str()?.to_owned();
    let revision = snapshot.get("config_revision")?.as_str()?.to_owned();
    if epoch.is_empty() || revision.is_empty() {
        return None;
    }
    Some(CoreKey {
        pid,
        started_at,
        epoch,
        revision,
    })
}

fn validate_snapshot(paths: &CorePaths, snapshot: &Value) -> Result<CoreKey, Code> {
    if snapshot.get("api_version").and_then(Value::as_u64) != Some(3) {
        return Err(Code::ConfigInvalid);
    }
    let settings = snapshot.get("settings").ok_or(Code::ConfigInvalid)?;
    if settings.get("config_path").and_then(Value::as_str) != paths.config.to_str()
        || settings.get("control_addr").and_then(Value::as_str)
            != Some(paths.control_addr()?.as_str())
    {
        return Err(Code::ConfigInvalid);
    }
    let data_addr = settings
        .get("data_addr")
        .and_then(Value::as_str)
        .ok_or(Code::ConfigInvalid)?;
    crate::paths::loopback_addr(data_addr)?;
    if snapshot["status"]["ready"].as_bool() != Some(true)
        || snapshot["core"]["state"].as_str() != Some("running")
    {
        return Err(Code::CoreRunning);
    }
    let key = core_key(snapshot).ok_or(Code::ConfigInvalid)?;
    let verified = paths
        .verified
        .as_ref()
        .ok_or(Code::CoreIdentityUnverified)?;
    if key.pid != verified.identity.pid
        || key.started_at != verified.identity.started_at
        || verified.data_addr != data_addr
    {
        return Err(Code::CoreIdentityMismatch);
    }
    if snapshot
        .get("generated_at")
        .and_then(Value::as_str)
        .and_then(rfc3339_nanos)
        .is_none()
    {
        return Err(Code::ConfigInvalid);
    }
    Ok(key)
}

async fn current_snapshot(store: &SettingsStore) -> Result<(CorePaths, Value, CoreKey), Code> {
    let paths = store.target_snapshot()?.paths;
    let snapshot = services::json(&paths, "/api/v3/snapshot").await?;
    let key = validate_snapshot(&paths, &snapshot)?;
    Ok((paths, snapshot, key))
}

fn same_core(left: &CoreKey, right: &CoreKey) -> bool {
    left == right
}

fn legacy_candidates(
    snapshot: &Value,
    endpoint: &Value,
    selection: &Value,
) -> Option<(Vec<StoredCandidate>, Vec<StoredCandidate>)> {
    let public_model = endpoint.get("model")?.as_str()?;
    let routing = selection.get("routing")?;
    if !selection["allocation"].is_null() || !routing["next_change"].is_null() {
        return None;
    }
    // endpoint.upstreams contains compatible providers, not an active plan.
    let mut actual = Vec::new();
    for item in routing.get("plan")?.as_array()? {
        let provider = item.get("provider")?.as_str()?;
        let model = item
            .get("model")
            .map_or(Some(public_model), Value::as_str)?;
        add_candidate(&mut actual, candidate(snapshot, provider, model)?);
    }
    let primary = routing["primary"]["provider"].as_str()?;
    if !actual.iter().any(|item| item.provider == primary) {
        return None;
    }
    Some((actual.clone(), legacy_upper(snapshot, endpoint, &actual)?))
}

fn legacy_upper(
    snapshot: &Value,
    endpoint: &Value,
    actual: &[StoredCandidate],
) -> Option<Vec<StoredCandidate>> {
    let mut upper = actual.to_vec();
    let mut models = endpoint
        .get("models")
        .and_then(Value::as_array)
        .map(|items| {
            items
                .iter()
                .filter_map(|item| item.as_str().map(str::to_owned))
                .collect::<BTreeSet<_>>()
        })
        .unwrap_or_default();
    if let Some(model) = endpoint.get("model").and_then(Value::as_str) {
        models.insert(model.to_owned());
    }
    let providers = snapshot.get("providers").and_then(Value::as_array)?;
    let mut declared = BTreeSet::new();
    for provider in providers {
        let Some(id) = provider.get("id").and_then(Value::as_str) else {
            continue;
        };
        let Some(rows) = provider.get("models").and_then(Value::as_array) else {
            continue;
        };
        for row in rows {
            let Some(model) = row.get("id").and_then(Value::as_str) else {
                continue;
            };
            if models.contains(model) {
                if let Some(candidate) = candidate(snapshot, id, model) {
                    declared.insert(model.to_owned());
                    add_candidate(&mut upper, candidate);
                }
            }
        }
    }
    if models.iter().any(|model| !declared.contains(model)) {
        return None;
    }
    Some(upper)
}

fn instance_candidates(snapshot: &Value, preview: &Value) -> Option<Vec<StoredCandidate>> {
    let route = preview.get("route")?;
    if !matches!(
        route.get("spec_mode").and_then(Value::as_str),
        Some("min" | "max")
    ) {
        return None;
    }
    if route
        .get("allocation")
        .is_some_and(|value| !value.is_null())
        || route
            .get("next_change")
            .is_some_and(|value| !value.is_null())
        || route
            .get("reasons")
            .and_then(Value::as_array)
            .is_some_and(|items| !items.is_empty())
        || route
            .get("incompatible")
            .and_then(Value::as_array)
            .is_some_and(|items| !items.is_empty())
    {
        return None;
    }
    let order = route.get("order")?.as_array()?;
    if order.is_empty() {
        return None;
    }
    let mut actual = Vec::new();
    for item in order {
        let provider = item.get("provider").and_then(Value::as_str)?;
        let model = item.get("model").and_then(Value::as_str)?;
        if model.is_empty() {
            return None;
        }
        add_candidate(&mut actual, candidate(snapshot, provider, model)?);
    }
    Some(actual)
}

fn verdict_for(
    snapshot: &Value,
    actual: &[StoredCandidate],
    upper: &[StoredCandidate],
) -> (Verdict, Vec<StoredCandidate>) {
    if actual.is_empty() {
        return (Verdict::Unknown, Vec::new());
    }
    let mut open = Vec::new();
    let mut actual_frozen = true;
    let mut actual_unknown = false;
    for row in actual {
        match horizon(snapshot, &row.provider) {
            Horizon::Open => {
                actual_frozen = false;
                open.push(row.clone());
            }
            Horizon::Frozen => {}
            Horizon::Unknown => actual_unknown = true,
        }
    }
    if !open.is_empty() {
        return (Verdict::Available, open);
    }
    if actual_unknown || !actual_frozen {
        return (Verdict::Unknown, open);
    }
    for row in upper {
        match horizon(snapshot, &row.provider) {
            Horizon::Open => return (Verdict::Unknown, open),
            Horizon::Frozen => {}
            Horizon::Unknown => return (Verdict::Unknown, open),
        }
    }
    (Verdict::Frozen, open)
}

async fn evaluate_route(
    paths: &CorePaths,
    snapshot: &Value,
    route: &str,
) -> Result<RouteEvidence, Code> {
    let core = core_key(snapshot).ok_or(Code::ConfigInvalid)?;
    let endpoints = snapshot
        .get("endpoints")
        .and_then(Value::as_array)
        .ok_or(Code::ConfigInvalid)?;
    let endpoint = endpoints
        .iter()
        .find(|item| item.get("id").and_then(Value::as_str) == Some(route))
        .ok_or(Code::ConfigInvalid)?;
    let selections = snapshot
        .get("selections")
        .and_then(Value::as_array)
        .ok_or(Code::ConfigInvalid)?;
    let selection = selections
        .iter()
        .find(|item| item.get("endpoint").and_then(Value::as_str) == Some(route))
        .ok_or(Code::ConfigInvalid)?;
    let unknown = || RouteEvidence {
        route: route.to_owned(),
        verdict: Some(Verdict::Unknown),
        core: Some(core.clone()),
        ..Default::default()
    };
    if !selection["allocation"].is_null() {
        return Ok(unknown());
    }

    let body = json!({
        "at": snapshot.get("generated_at").cloned().unwrap_or(Value::Null),
        "draft": {},
        "subject": {"route": route}
    });
    let Ok(preview) = services::post_json(paths, "/api/v3/routing/preview", &body).await else {
        return Ok(unknown());
    };
    if !preview["route"].is_object() || !preview["route"]["allocation"].is_null() {
        return Ok(unknown());
    }
    let instance = preview
        .get("route")
        .and_then(|route| route.get("spec_mode"))
        .and_then(Value::as_str)
        .is_some_and(|mode| mode == "min" || mode == "max");
    if instance {
        let Some(actual) = instance_candidates(snapshot, &preview) else {
            return Ok(unknown());
        };
        let (verdict, open) = verdict_for(snapshot, &actual, &actual);
        return Ok(RouteEvidence {
            route: route.to_owned(),
            verdict: Some(verdict),
            core: Some(core),
            actual,
            open,
        });
    }
    let Some((actual, upper)) = legacy_candidates(snapshot, endpoint, selection) else {
        return Ok(unknown());
    };
    let (verdict, open) = verdict_for(snapshot, &actual, &upper);
    Ok(RouteEvidence {
        route: route.to_owned(),
        verdict: Some(verdict),
        core: Some(core),
        actual,
        open,
    })
}

fn reconcile(agent: &mut StoredAgent, current: Option<&str>) -> bool {
    // Model equality does not prove which writer committed, or that an opt-in's
    // other fields committed. An interrupted operation needs deliberate review.
    if agent.arming.is_some() || agent.pending.is_some() {
        return !std::mem::replace(&mut agent.needs_check, true);
    }
    let mut changed = false;
    if let Some(active) = agent.active.clone() {
        if current == Some(active.after.as_str()) {
            if agent.needs_check {
                agent.needs_check = false;
                changed = true;
            }
        } else if current == Some(active.before.as_str()) {
            agent.active = None;
            // A confirmed recovery ends the processing latch. A manual switch
            // back before recovery keeps it for the same freeze.
            agent.latched = !active.recovered;
            agent.needs_check = false;
            changed = true;
        } else {
            agent.active = None;
            agent.latched = true;
            agent.needs_check = true;
            changed = true;
        }
    }
    if agent.active.is_none() && agent.pending.is_none() && !agent.latched {
        if let Some(value) = current {
            if editor::quota_is_opencode_ref(value)
                && agent.fallback_model.as_deref() != Some(value)
                && agent.last_subscription.as_deref() != Some(value)
            {
                agent.last_subscription = Some(value.to_owned());
                changed = true;
            }
        }
    }
    changed
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
enum Recovery {
    None,
    Confirmed,
    Unconfirmed,
    Unavailable,
}

fn recovery(
    agent: &StoredAgent,
    evidence: Option<&RouteEvidence>,
    current: Option<&str>,
) -> Recovery {
    if agent.needs_check {
        return Recovery::Unavailable;
    }
    if let Some(active) = &agent.active {
        if current != Some(active.after.as_str()) {
            return Recovery::None;
        }
        if active.recovered {
            return Recovery::Confirmed;
        }
    } else if !agent.latched || current != agent.router_model.as_deref() {
        return Recovery::None;
    }
    let Some(freeze) = &agent.freeze else {
        return Recovery::None;
    };
    let Some(evidence) = evidence else {
        return Recovery::Unavailable;
    };
    if evidence.verdict != Some(Verdict::Available) {
        return Recovery::None;
    }
    let Some(core) = &evidence.core else {
        return Recovery::Unavailable;
    };
    if core.pid != freeze.core_pid
        || core.started_at != freeze.core_started_at
        || core.epoch != freeze.server_epoch
        || core.revision != freeze.config_revision
        || evidence.route != freeze.route
        || evidence.actual.len() != freeze.candidates.len()
        || !same_candidates(&evidence.actual, &freeze.candidates)
    {
        return Recovery::Unconfirmed;
    }
    if evidence.open.is_empty() {
        return Recovery::None;
    }
    // The snapshot exposes neither a matching managed credential identity nor
    // a positive thaw receipt; a managed key is resolved again from storage.
    if evidence
        .open
        .iter()
        .any(|candidate| candidate.credential_source == "env")
    {
        Recovery::Confirmed
    } else {
        Recovery::Unconfirmed
    }
}

fn state_from(
    store: &SettingsStore,
    target: &Target,
    live: &[editor::QuotaAgentFile],
    evidence: &BTreeMap<String, RouteEvidence>,
) -> Result<QuotaState, Code> {
    let path = path_key(&target.path);
    let agents = with_quota(store, |quota| {
        let Some(path) = path.as_ref() else {
            return Ok(Vec::new());
        };
        let mut views = Vec::new();
        for live in live {
            let record = quota
                .files
                .get_mut(path)
                .and_then(|file| file.agents.get_mut(&live.agent_id));
            let Some(record) = record else {
                views.push(QuotaAgent {
                    agent_id: live.agent_id.clone(),
                    current_model: live.current.clone(),
                    armed: false,
                    router_model: None,
                    fallback_model: None,
                    switched_to: None,
                    switched_at: None,
                    last_subscription: None,
                    verdict: "unknown",
                    recovery: "none",
                    latched: false,
                    needs_check: false,
                });
                continue;
            };
            reconcile(record, live.current.as_deref());
            let route = record
                .router_model
                .as_deref()
                .and_then(editor::quota_route_id);
            let route_evidence = route.as_ref().and_then(|route| evidence.get(route));
            let recovered = recovery(record, route_evidence, live.current.as_deref());
            if recovered == Recovery::Confirmed {
                if let Some(active) = &mut record.active {
                    active.recovered = true;
                }
                record.latched = false;
            } else if recovered == Recovery::Unconfirmed {
                record.latched = true;
            }
            if let Some(active) = &mut record.active {
                if active.recovered
                    && route_evidence.is_some_and(|value| value.verdict == Some(Verdict::Frozen))
                {
                    active.recovered = false;
                    record.latched = false;
                }
            }
            let verdict = route_evidence
                .and_then(|value| value.verdict)
                .unwrap_or(Verdict::Unknown);
            views.push(QuotaAgent {
                agent_id: live.agent_id.clone(),
                current_model: live.current.clone(),
                armed: record.router_model.is_some(),
                router_model: record.router_model.clone(),
                fallback_model: record.fallback_model.clone(),
                switched_to: record.active.as_ref().map(|active| active.after.clone()),
                switched_at: record.active.as_ref().map(|active| active.switched_at),
                last_subscription: record.last_subscription.clone(),
                verdict: verdict.wire(),
                recovery: match recovered {
                    Recovery::None => "none",
                    Recovery::Confirmed => "confirmed",
                    Recovery::Unconfirmed => "unconfirmed",
                    Recovery::Unavailable => "unavailable",
                },
                latched: record.latched,
                needs_check: record.needs_check,
            });
        }
        Ok(views)
    })?;
    Ok(QuotaState {
        target: target_view(target),
        agents,
    })
}

fn routes_for(quota: &StoredQuota, path: &str) -> BTreeSet<String> {
    quota
        .files
        .get(path)
        .into_iter()
        .flat_map(|file| file.agents.values())
        .filter_map(|agent| {
            agent
                .router_model
                .clone()
                .or_else(|| agent.arming.as_ref().map(|arming| arming.router.clone()))
        })
        .filter_map(|value| editor::quota_route_id(&value))
        .collect()
}

fn selected_target(store: &SettingsStore, plans: &Plans) -> Result<Target, Code> {
    let mut plans = plans.0.lock().map_err(|_| Code::Io)?;
    let target = plans.target_for_editor(store)?;
    if !plans.read_allowed() || !target.chosen {
        return Err(Code::OpencodeSelectionRequired);
    }
    Ok(target)
}

fn same_generation(left: &str, right: &str) -> bool {
    !left.is_empty() && left == right
}

#[tauri::command]
pub async fn opencode_quota_read(app: tauri::AppHandle) -> Result<QuotaState, Code> {
    let store = app.state::<Arc<SettingsStore>>();
    let _operation = store.reserve()?;
    let plans = app.state::<Plans>();
    let target = {
        let mut plans = plans.0.lock().map_err(|_| Code::Io)?;
        plans.target_for_editor(&store)?
    };
    let live = if target.chosen && !target.missing && target.path.exists() {
        editor::quota_agents(&target)?
    } else {
        Vec::new()
    };
    let quota = read_quota(&store)?;
    let routes = path_key(&target.path)
        .map(|path| routes_for(&quota, &path))
        .unwrap_or_default();
    let mut evidence = BTreeMap::new();
    if !routes.is_empty() {
        if let Ok((paths, snapshot, _)) = current_snapshot(&store).await {
            for route in routes {
                if let Ok(value) = evaluate_route(&paths, &snapshot, &route).await {
                    evidence.insert(route, value);
                } else {
                    evidence.insert(route, RouteEvidence::default());
                }
            }
        }
    }
    state_from(&store, &target, &live, &evidence)
}

#[tauri::command]
pub async fn opencode_quota_switch(
    app: tauri::AppHandle,
    generation: String,
    agent_id: String,
) -> Result<SwitchResult, Code> {
    let store = app.state::<Arc<SettingsStore>>();
    let _operation = store.reserve()?;
    let plans = app.state::<Plans>();
    let target = selected_target(&store, &plans)?;
    if target.missing {
        return Err(Code::OpencodeTargetMissing);
    }
    if !same_generation(&target.generation, &generation) || !editor::quota_valid_agent_id(&agent_id)
    {
        let state = state_from(
            &store,
            &target,
            &editor::quota_agents(&target).unwrap_or_default(),
            &BTreeMap::new(),
        )?;
        return Ok(SwitchResult {
            outcome: SwitchOutcome::Changed,
            record_saved: true,
            projection: None,
            state,
        });
    }
    let path = path_key(&target.path).ok_or(Code::SettingsInvalid)?;
    // Reconcile the selected file against any persisted pending/active record
    // before deciding that the processing latch may skip this request. An
    // external or GUI switch-back is therefore observed here, not trusted from
    // a cached `switched_to` flag.
    let live = editor::quota_agents(&target).unwrap_or_default();
    let _ = state_from(&store, &target, &live, &BTreeMap::new())?;
    let binding = with_quota(&store, |quota| {
        Ok(quota
            .files
            .get(&path)
            .and_then(|file| file.agents.get(&agent_id))
            .cloned())
    })?
    .ok_or(Code::OpencodeUnsupported)?;
    let (Some(router), Some(fallback)) =
        (binding.router_model.clone(), binding.fallback_model.clone())
    else {
        let state = state_from(&store, &target, &live, &BTreeMap::new())?;
        return Ok(SwitchResult {
            outcome: SwitchOutcome::NotArmed,
            record_saved: true,
            projection: None,
            state,
        });
    };
    if binding.arming.is_some()
        || binding.pending.is_some()
        || binding.active.is_some()
        || binding.latched
        || binding.needs_check
    {
        let state = state_from(&store, &target, &live, &BTreeMap::new())?;
        return Ok(SwitchResult {
            outcome: SwitchOutcome::AlreadyProcessing,
            record_saved: true,
            projection: None,
            state,
        });
    }
    let (paths, before_snapshot, before_core) = match current_snapshot(&store).await {
        Ok(value) => value,
        Err(_) => {
            let state = state_from(
                &store,
                &target,
                &editor::quota_agents(&target).unwrap_or_default(),
                &BTreeMap::new(),
            )?;
            return Ok(SwitchResult {
                outcome: SwitchOutcome::Unavailable,
                record_saved: true,
                projection: None,
                state,
            });
        }
    };
    let Some(route) = editor::quota_route_id(&router) else {
        return Err(Code::OpencodeUnsupported);
    };
    let evidence = match evaluate_route(&paths, &before_snapshot, &route).await {
        Ok(value) => value,
        Err(_) => {
            let state = state_from(
                &store,
                &target,
                &editor::quota_agents(&target).unwrap_or_default(),
                &BTreeMap::new(),
            )?;
            return Ok(SwitchResult {
                outcome: SwitchOutcome::Unavailable,
                record_saved: true,
                projection: None,
                state,
            });
        }
    };
    if evidence.verdict != Some(Verdict::Frozen) {
        let mut map = BTreeMap::new();
        map.insert(route, evidence);
        let state = state_from(
            &store,
            &target,
            &editor::quota_agents(&target).unwrap_or_default(),
            &map,
        )?;
        return Ok(SwitchResult {
            outcome: SwitchOutcome::NotFrozen,
            record_saved: true,
            projection: None,
            state,
        });
    }
    let data_addr = before_snapshot["settings"]["data_addr"]
        .as_str()
        .ok_or(Code::ConfigInvalid)?;
    let after = match current_snapshot(&store).await {
        Ok((_, snapshot, core)) => (snapshot, core),
        Err(_) => {
            let state = state_from(
                &store,
                &target,
                &editor::quota_agents(&target).unwrap_or_default(),
                &BTreeMap::new(),
            )?;
            return Ok(SwitchResult {
                outcome: SwitchOutcome::Unavailable,
                record_saved: true,
                projection: None,
                state,
            });
        }
    };
    if !same_core(&before_core, &after.1)
        || before_snapshot["server_epoch"].as_str() != after.0["server_epoch"].as_str()
        || before_snapshot["config_revision"].as_str() != after.0["config_revision"].as_str()
    {
        let state = state_from(
            &store,
            &target,
            &editor::quota_agents(&target).unwrap_or_default(),
            &BTreeMap::new(),
        )?;
        return Ok(SwitchResult {
            outcome: SwitchOutcome::Unavailable,
            record_saved: true,
            projection: None,
            state,
        });
    }
    let after_evidence = match evaluate_route(&paths, &after.0, &route).await {
        Ok(value) => value,
        Err(_) => {
            let state = state_from(
                &store,
                &target,
                &editor::quota_agents(&target).unwrap_or_default(),
                &BTreeMap::new(),
            )?;
            return Ok(SwitchResult {
                outcome: SwitchOutcome::Unavailable,
                record_saved: true,
                projection: None,
                state,
            });
        }
    };
    if after_evidence.verdict != Some(Verdict::Frozen) {
        let mut map = BTreeMap::new();
        map.insert(route, after_evidence);
        let state = state_from(
            &store,
            &target,
            &editor::quota_agents(&target).unwrap_or_default(),
            &map,
        )?;
        return Ok(SwitchResult {
            outcome: SwitchOutcome::NotFrozen,
            record_saved: true,
            projection: None,
            state,
        });
    }
    let evidence = after_evidence;
    let freeze = StoredFreeze {
        core_pid: before_core.pid,
        core_started_at: before_core.started_at,
        server_epoch: before_core.epoch.clone(),
        config_revision: before_core.revision.clone(),
        route: route.clone(),
        candidates: evidence.actual.clone(),
    };
    let now = now_ms()?;
    let mut pending_saved = true;
    if with_quota(&store, |quota| {
        let record = quota
            .files
            .get_mut(&path)
            .and_then(|file| file.agents.get_mut(&agent_id))
            .ok_or(Code::OpencodeUnsupported)?;
        record.pending = Some(StoredPending {
            before: router.clone(),
            after: fallback.clone(),
            started_at: now,
        });
        Ok(())
    })
    .is_err()
    {
        pending_saved = false;
    }
    if !pending_saved {
        let mut map = BTreeMap::new();
        map.insert(route, evidence);
        let state = state_from(
            &store,
            &target,
            &editor::quota_agents(&target).unwrap_or_default(),
            &map,
        )?;
        return Ok(SwitchResult {
            outcome: SwitchOutcome::Blocked,
            record_saved: false,
            projection: None,
            state,
        });
    }
    let write = (|| {
        let mut plans_guard = plans.0.lock().map_err(|_| Code::Io)?;
        editor::quota_switch(
            &store,
            &mut plans_guard,
            target.clone(),
            &agent_id,
            &editor::QuotaRouterTarget {
                model: &router,
                data_addr,
                state_dir: &paths.state,
            },
            &fallback,
        )
    })();
    match write {
        Ok(editor::QuotaSwitchWrite {
            undo_id,
            at,
            projection,
        }) => {
            let saved = with_quota(&store, |quota| {
                let record = quota
                    .files
                    .get_mut(&path)
                    .and_then(|file| file.agents.get_mut(&agent_id))
                    .ok_or(Code::OpencodeUnsupported)?;
                record.pending = None;
                record.freeze = Some(freeze);
                record.active = Some(StoredActive {
                    before: router.clone(),
                    after: fallback.clone(),
                    switched_at: at,
                    undo_id: Some(undo_id.clone()),
                    recovered: false,
                });
                record.latched = true;
                record.needs_check = false;
                Ok(())
            })
            .is_ok();
            let mut map = BTreeMap::new();
            map.insert(route, evidence);
            let state = match state_from(
                &store,
                &target,
                &editor::quota_agents(&target).unwrap_or_default(),
                &map,
            ) {
                Ok(value) => value,
                Err(_) => QuotaState {
                    target: target_view(&target),
                    agents: Vec::new(),
                },
            };
            Ok(SwitchResult {
                outcome: SwitchOutcome::Switched,
                record_saved: saved,
                projection: Some(*projection),
                state,
            })
        }
        Err(failure) => {
            let (outcome, record_saved) = finish_failed_switch(&store, &path, &agent_id, failure);
            let mut map = BTreeMap::new();
            map.insert(route, evidence);
            let state = state_from(
                &store,
                &target,
                &editor::quota_agents(&target).unwrap_or_default(),
                &map,
            )?;
            Ok(SwitchResult {
                outcome,
                record_saved,
                projection: None,
                state,
            })
        }
    }
}

fn finish_failed_switch(
    store: &SettingsStore,
    path: &str,
    agent_id: &str,
    failure: editor::QuotaSwitchFailure,
) -> (SwitchOutcome, bool) {
    let editor::QuotaSwitchFailure::NotPublished(code) = failure else {
        // Keep the intent; reconcile will hold it even if the model matches.
        return (SwitchOutcome::Blocked, true);
    };
    let saved = with_quota(store, |quota| {
        if let Some(record) = quota
            .files
            .get_mut(path)
            .and_then(|file| file.agents.get_mut(agent_id))
        {
            record.pending = None;
        }
        Ok(())
    })
    .is_ok();
    let outcome = if saved
        && matches!(
            code,
            Code::OpencodeConflict | Code::OpencodeUnsupported | Code::OpencodeTargetMissing
        ) {
        SwitchOutcome::Changed
    } else {
        SwitchOutcome::Blocked
    };
    (outcome, saved)
}

#[tauri::command]
pub fn opencode_quota_disarm(app: tauri::AppHandle, agent_id: String) -> Result<QuotaState, Code> {
    let store = app.state::<Arc<SettingsStore>>();
    let _operation = store.reserve()?;
    let plans = app.state::<Plans>();
    let target = selected_target(&store, &plans)?;
    let path = path_key(&target.path).ok_or(Code::SettingsInvalid)?;
    with_quota(&store, |quota| {
        if let Some(record) = quota
            .files
            .get_mut(&path)
            .and_then(|file| file.agents.get_mut(&agent_id))
        {
            record.router_model = None;
            record.fallback_model = None;
            record.freeze = None;
            record.arming = None;
            record.pending = None;
            record.active = None;
            record.latched = false;
            record.needs_check = false;
        }
        Ok(())
    })?;
    let live = if !target.missing && target.path.exists() {
        editor::quota_agents(&target).unwrap_or_default()
    } else {
        Vec::new()
    };
    state_from(&store, &target, &live, &BTreeMap::new())
}

#[tauri::command]
pub fn opencode_quota_remember(
    app: tauri::AppHandle,
    agents: Vec<RememberAgent>,
) -> Result<(), Code> {
    let store = app.state::<Arc<SettingsStore>>();
    let _operation = store.reserve()?;
    let plans = app.state::<Plans>();
    let target = selected_target(&store, &plans)?;
    if agents.len() > MAX_AGENTS {
        return Err(Code::ConfigInvalid);
    }
    let live = if !target.missing && target.path.exists() {
        editor::quota_agents(&target)?
    } else {
        Vec::new()
    };
    let known: BTreeSet<&str> = live.iter().map(|agent| agent.agent_id.as_str()).collect();
    let path = path_key(&target.path).ok_or(Code::SettingsInvalid)?;
    let mut seen = BTreeSet::new();
    let mut remembered = Vec::new();
    for agent in &agents {
        if !seen.insert(agent.agent_id.clone()) || !known.contains(agent.agent_id.as_str()) {
            return Err(Code::ConfigInvalid);
        }
        if !editor::quota_is_opencode_ref(&agent.model) {
            return Err(Code::OpencodeUnsupported);
        }
        remembered.push((agent.agent_id.clone(), agent.model.clone()));
    }
    with_quota(&store, |quota| {
        let file = quota.files.entry(path.clone()).or_default();
        for (agent_id, model) in remembered {
            file.agents.entry(agent_id).or_default().last_subscription = Some(model);
        }
        Ok(())
    })
}

// Stage only the new intent, leaving the last confirmed settings untouched.
pub(super) fn prepare_auto_bindings(
    store: &SettingsStore,
    path: &Path,
    bindings: &[AutoBinding],
) -> Result<(), Code> {
    let path = path_key(path).ok_or(Code::SettingsInvalid)?;
    with_quota(store, |quota| {
        let file = quota.files.entry(path.clone()).or_default();
        for binding in bindings {
            let record = file.agents.entry(binding.agent_id.clone()).or_default();
            if record.arming.is_some() || record.pending.is_some() {
                return Err(Code::OpencodeRecoveryRequired);
            }
            record.arming = Some(StoredArming {
                before: binding.before.clone(),
                router: binding.router.clone(),
                fallback: binding.fallback.clone(),
            });
        }
        Ok(())
    })
}

pub(super) fn discard_auto_bindings(
    store: &SettingsStore,
    path: &Path,
    bindings: &[AutoBinding],
) -> Result<(), Code> {
    let path = path_key(path).ok_or(Code::SettingsInvalid)?;
    with_quota(store, |quota| {
        if let Some(file) = quota.files.get_mut(&path) {
            for binding in bindings {
                if let Some(record) = file.agents.get_mut(&binding.agent_id) {
                    record.arming = None;
                    if *record == StoredAgent::default() {
                        file.agents.remove(&binding.agent_id);
                    }
                }
            }
            if file.agents.is_empty() {
                quota.files.remove(&path);
            }
        }
        Ok(())
    })
}

pub(super) fn apply_auto_bindings(
    store: &SettingsStore,
    path: &Path,
    bindings: &[AutoBinding],
) -> Result<(), Code> {
    let path = path_key(path).ok_or(Code::SettingsInvalid)?;
    with_quota(store, |quota| {
        let file = quota.files.entry(path.clone()).or_default();
        for binding in bindings {
            let record = file.agents.entry(binding.agent_id.clone()).or_default();
            // A same-route preview or fallback edit is not evidence of thaw.
            if record
                .router_model
                .as_deref()
                .and_then(editor::quota_route_id)
                != editor::quota_route_id(&binding.router)
            {
                record.freeze = None;
                record.active = None;
                record.latched = false;
                record.needs_check = false;
            }
            record.router_model = Some(binding.router.clone());
            record.fallback_model = Some(binding.fallback.clone());
            record.arming = None;
        }
        Ok(())
    })
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::settings::CoreOwnership;

    struct Idle;
    impl CoreOwnership for Idle {
        fn with_running(
            &self,
            update: &mut dyn FnMut(bool) -> Result<(), crate::manager::ManagerError>,
        ) -> Result<(), crate::manager::ManagerError> {
            update(false)
        }
    }

    fn snapshot(
        revision: &str,
        generated: &str,
        providers: Value,
        endpoints: Value,
        selections: Value,
    ) -> Value {
        json!({
            "api_version": 3,
            "server_epoch": "00000000-0000-4000-8000-000000000000",
            "config_revision": revision,
            "generated_at": generated,
            "core": {"pid": 123, "started_at": 456, "state": "running"},
            "status": {"ready": true},
            "settings": {
                "config_path": "/fixture/config.toml",
                "control_addr": "127.0.0.1:19002",
                "data_addr": "127.0.0.1:19003"
            },
            "providers": providers,
            "endpoints": endpoints,
            "selections": selections
        })
    }

    fn provider(id: &str, model: &str, frozen: Option<&str>) -> Value {
        json!({
            "id": id,
            "name": id,
            "api": "openai-compatible",
            "credential_source": "env",
            "preset": null,
            "base_url": "https://example.invalid/v1",
            "cache_ttl_seconds": 300,
            "models": [{"id": model, "upstream": model, "context_limit": 8192, "output_limit": 4096}],
            "quota_frozen_until": frozen,
        })
    }

    fn endpoint(upstreams: Value, models: Value) -> Value {
        json!({
            "id": "review",
            "default": "a",
            "models": models,
            "model": "m",
            "upstreams": upstreams,
            "context_limit": 8192,
            "output_limit": 4096
        })
    }

    fn selection(routing: Option<Value>) -> Value {
        let mut value = json!({
            "endpoint": "review",
            "current": "a",
            "generation": "1",
            "selected_at": "2026-11-30T00:00:00Z",
            "default": "a",
            "reset_from": null,
            "finishing_sessions": {}
        });
        if let Some(routing) = routing {
            value["routing"] = routing;
        }
        value
    }

    fn plan_selection() -> Value {
        selection(Some(
            json!({"plan":[{"provider":"a"}], "primary":{"provider":"a"}}),
        ))
    }

    fn legacy_evidence(snapshot: &Value) -> RouteEvidence {
        let endpoint = &snapshot["endpoints"][0];
        let selection = &snapshot["selections"][0];
        let Some((actual, upper)) = legacy_candidates(snapshot, endpoint, selection) else {
            return RouteEvidence::default();
        };
        let (verdict, open) = verdict_for(snapshot, &actual, &upper);
        RouteEvidence {
            route: "review".into(),
            verdict: Some(verdict),
            core: core_key(snapshot),
            actual,
            open,
        }
    }

    #[test]
    fn accepts_a_future_horizon_and_rejects_an_expired_one() {
        let future = snapshot(
            "a".repeat(64).as_str(),
            "2026-11-30T00:00:00Z",
            json!([provider("a", "m", Some("2026-11-30T02:00:00Z"))]),
            json!([endpoint(
                json!([{"provider": "a", "model": "m"}]),
                json!(["m"])
            )]),
            json!([plan_selection()]),
        );
        assert_eq!(legacy_evidence(&future).verdict, Some(Verdict::Frozen));
        let expired = snapshot(
            "a".repeat(64).as_str(),
            "2026-11-30T00:00:00Z",
            json!([provider("a", "m", Some("2026-11-29T00:00:00Z"))]),
            json!([endpoint(
                json!([{"provider": "a", "model": "m"}]),
                json!(["m"])
            )]),
            json!([plan_selection()]),
        );
        assert_eq!(legacy_evidence(&expired).verdict, Some(Verdict::Unknown));
    }

    #[test]
    fn allocation_or_missing_plan_cannot_prove_a_compatible_provider_recovered() {
        let mut allocation = selection(None);
        allocation["allocation"] = json!({"state":"unavailable"});
        for selection in [
            allocation,
            selection(None),
            selection(Some(json!({"plan": []}))),
        ] {
            let value = snapshot(
                &"a".repeat(64),
                "2026-11-30T00:00:00Z",
                json!([
                    provider("a", "m", Some("2026-11-30T02:00:00Z")),
                    provider("b", "m", None)
                ]),
                json!([endpoint(
                    json!([{"provider":"a","model":"m"}, {"provider":"b","model":"m"}]),
                    json!(["m"])
                )]),
                json!([selection]),
            );
            let evidence = legacy_evidence(&value);
            assert_ne!(evidence.verdict, Some(Verdict::Available));
            assert!(evidence.open.is_empty());
        }
    }

    #[test]
    fn interrupted_model_preserving_opt_in_does_not_arm_from_model_equality() {
        let mut agent = StoredAgent {
            arming: Some(StoredArming {
                before: Some("model-router/review".into()),
                router: "model-router/review".into(),
                fallback: "openai/gpt".into(),
            }),
            ..Default::default()
        };
        assert!(reconcile(&mut agent, Some("model-router/review")));
        assert!(agent.router_model.is_none());
        assert!(agent.arming.is_some());
        assert!(agent.needs_check);
    }

    #[test]
    fn a_compatible_unfrozen_provider_keeps_an_actual_freeze_unknown() {
        let value = snapshot(
            "a".repeat(64).as_str(),
            "2026-11-30T00:00:00Z",
            json!([
                provider("a", "m", Some("2026-11-30T02:00:00Z")),
                provider("b", "m", None)
            ]),
            json!([endpoint(
                json!([{"provider": "a", "model": "m"}, {"provider": "b", "model": "m"}]),
                json!(["m"])
            )]),
            json!([plan_selection()]),
        );
        assert_eq!(legacy_evidence(&value).verdict, Some(Verdict::Unknown));
    }

    #[test]
    fn a_new_core_or_revision_is_not_a_confirmed_recovery() {
        let quote = StoredFreeze {
            core_pid: 1,
            core_started_at: 2,
            server_epoch: "00000000-0000-4000-8000-000000000000".into(),
            config_revision: "a".repeat(64),
            route: "review".into(),
            candidates: vec![StoredCandidate {
                provider: "a".into(),
                model: "m".into(),
                credential_source: "env".into(),
                base_url: "https://example.invalid/v1".into(),
            }],
        };
        let evidence = RouteEvidence {
            route: "review".into(),
            verdict: Some(Verdict::Available),
            core: Some(CoreKey {
                pid: 9,
                started_at: 2,
                epoch: "00000000-0000-4000-8000-000000000000".into(),
                revision: "a".repeat(64),
            }),
            actual: quote.candidates.clone(),
            open: quote.candidates.clone(),
        };
        let agent = StoredAgent {
            router_model: Some("model-router/review".into()),
            fallback_model: Some("openai/gpt".into()),
            freeze: Some(quote),
            pending: None,
            active: None,
            latched: true,
            ..Default::default()
        };
        assert_eq!(
            recovery(&agent, Some(&evidence), Some("model-router/review")),
            Recovery::Unconfirmed
        );
    }

    #[test]
    fn quota_file_validation_accepts_only_the_new_shape() {
        let mut quota = StoredQuota {
            version: VERSION,
            files: BTreeMap::new(),
        };
        assert!(validate(&quota).is_ok());
        let mut file = StoredFile::default();
        file.agents.insert(
            "reviewer".into(),
            StoredAgent {
                router_model: Some("model-router/review".into()),
                fallback_model: Some("openai/gpt".into()),
                latched: true,
                ..Default::default()
            },
        );
        quota.files.insert("/fixture/opencode.jsonc".into(), file);
        assert!(validate(&quota).is_ok());
    }

    #[test]
    fn settings_are_path_and_agent_scoped_and_private() {
        let root = tempfile::tempdir().unwrap();
        let home = root.path().join("home");
        let config = root.path().join("config");
        fs::create_dir_all(&home).unwrap();
        fs::create_dir_all(&config).unwrap();
        let store = SettingsStore::new(home, config, Arc::new(Idle));
        apply_auto_bindings(
            &store,
            Path::new("/fixture/opencode.jsonc"),
            &[AutoBinding {
                agent_id: "reviewer".into(),
                before: Some("openai/gpt".into()),
                router: "model-router/review".into(),
                fallback: "openai/gpt".into(),
            }],
        )
        .unwrap();
        let quota = read_quota(&store).unwrap();
        assert!(quota.files.contains_key("/fixture/opencode.jsonc"));
        let path = store.app_config_dir().join(FILE);
        assert_eq!(
            fs::metadata(&path).unwrap().permissions().mode() & 0o777,
            0o600
        );
    }

    #[test]
    fn unreadable_settings_fail_before_any_jsonc_write() {
        let root = tempfile::tempdir().unwrap();
        let store = SettingsStore::new(
            root.path().join("home"),
            root.path().join("config"),
            Arc::new(Idle),
        );
        fs::create_dir_all(store.app_config_dir()).unwrap();
        let path = store.app_config_dir().join(FILE);
        fs::write(&path, b"{\"version\":2,\"files\":{\"bad\":{}}}").unwrap();
        fs::set_permissions(&path, fs::Permissions::from_mode(0o600)).unwrap();
        assert_eq!(read_quota(&store), Err(Code::SettingsInvalid));
    }
    #[test]
    fn no_freeze_is_available_and_a_generation_mismatch_is_still_rejected() {
        let value = snapshot(
            "a".repeat(64).as_str(),
            "2026-11-30T00:00:00Z",
            json!([provider("a", "m", None)]),
            json!([endpoint(
                json!([{"provider": "a", "model": "m"}]),
                json!(["m"])
            )]),
            json!([plan_selection()]),
        );
        assert_eq!(legacy_evidence(&value).verdict, Some(Verdict::Available));
        assert!(same_generation("7", "7"));
        assert!(!same_generation("7", "8"));
        assert!(!same_generation("", ""));
    }

    #[test]
    fn interrupted_fallback_holds_even_if_either_model_matches() {
        let agent = StoredAgent {
            router_model: Some("model-router/review".into()),
            fallback_model: Some("openai/gpt".into()),
            pending: Some(StoredPending {
                before: "model-router/review".into(),
                after: "openai/gpt".into(),
                started_at: 10,
            }),
            latched: true,
            ..Default::default()
        };
        for model in ["openai/gpt", "model-router/review", "openai/other"] {
            let mut held = agent.clone();
            assert!(reconcile(&mut held, Some(model)));
            assert!(held.pending.is_some());
            assert!(held.active.is_none());
            assert!(held.needs_check);
        }
    }

    #[test]
    fn confirmed_conflict_clears_only_intent_and_leaves_next_tick_eligible() {
        let root = tempfile::tempdir().unwrap();
        let store = SettingsStore::new(
            root.path().join("home"),
            root.path().join("config"),
            Arc::new(Idle),
        );
        let path = "/fixture/opencode.jsonc";
        let agent = StoredAgent {
            router_model: Some("model-router/review".into()),
            fallback_model: Some("openai/gpt".into()),
            last_subscription: Some("openai/previous".into()),
            ..Default::default()
        };
        with_quota(&store, |quota| {
            let record = quota
                .files
                .entry(path.into())
                .or_default()
                .agents
                .entry("reviewer".into())
                .or_default();
            *record = agent.clone();
            record.pending = Some(StoredPending {
                before: "model-router/review".into(),
                after: "openai/gpt".into(),
                started_at: 10,
            });
            Ok(())
        })
        .unwrap();
        let (outcome, saved) = finish_failed_switch(
            &store,
            path,
            "reviewer",
            editor::QuotaSwitchFailure::NotPublished(Code::OpencodeConflict),
        );
        assert!(matches!(outcome, SwitchOutcome::Changed));
        assert!(saved);
        let quota = read_quota(&store).unwrap();
        assert_eq!(quota.files[path].agents["reviewer"], agent);
    }

    #[test]
    fn recovery_requires_same_core_route_candidates_and_an_env_thaw() {
        let freeze = StoredFreeze {
            core_pid: 1,
            core_started_at: 2,
            server_epoch: "00000000-0000-4000-8000-000000000000".into(),
            config_revision: "a".repeat(64),
            route: "review".into(),
            candidates: vec![StoredCandidate {
                provider: "a".into(),
                model: "m".into(),
                credential_source: "env".into(),
                base_url: "https://example.invalid/v1".into(),
            }],
        };
        let core = CoreKey {
            pid: 1,
            started_at: 2,
            epoch: "00000000-0000-4000-8000-000000000000".into(),
            revision: "a".repeat(64),
        };
        let evidence = RouteEvidence {
            route: "review".into(),
            verdict: Some(Verdict::Available),
            core: Some(core),
            actual: freeze.candidates.clone(),
            open: freeze.candidates.clone(),
        };
        let agent = StoredAgent {
            router_model: Some("model-router/review".into()),
            fallback_model: Some("openai/gpt".into()),
            freeze: Some(freeze.clone()),
            pending: None,
            active: None,
            latched: true,
            ..Default::default()
        };
        assert_eq!(
            recovery(&agent, Some(&evidence), Some("model-router/review")),
            Recovery::Confirmed
        );

        let mut file_evidence = evidence.clone();
        file_evidence.open[0].credential_source = "file".into();
        assert_eq!(
            recovery(&agent, Some(&file_evidence), Some("model-router/review")),
            Recovery::Unconfirmed
        );

        let mut managed_evidence = evidence.clone();
        let mut managed_agent = agent.clone();
        managed_evidence.actual[0].credential_source = "managed_local".into();
        managed_evidence.open = managed_evidence.actual.clone();
        managed_agent.freeze.as_mut().unwrap().candidates = managed_evidence.actual.clone();
        assert_eq!(
            recovery(
                &managed_agent,
                Some(&managed_evidence),
                Some("model-router/review")
            ),
            Recovery::Unconfirmed
        );

        let mut restarted = evidence.clone();
        restarted.core.as_mut().unwrap().started_at = 99;
        assert_eq!(
            recovery(&agent, Some(&restarted), Some("model-router/review")),
            Recovery::Unconfirmed
        );

        let mut extended = evidence;
        extended.verdict = Some(Verdict::Frozen);
        assert_eq!(
            recovery(&agent, Some(&extended), Some("model-router/review")),
            Recovery::None
        );
    }

    #[test]
    fn corrupt_settings_block_apply_without_touching_the_jsonc() {
        let root = tempfile::tempdir().unwrap();
        let home = root.path().join("home");
        let config = root.path().join("config");
        fs::create_dir_all(&home).unwrap();
        fs::create_dir_all(&config).unwrap();
        let store = SettingsStore::new(home, config, Arc::new(Idle));
        let jsonc = root.path().join("opencode.jsonc");
        let original =
            b"{\n  \"agents\": {\"reviewer\": {\"model\": \"model-router/review\"}}\n}\n";
        fs::write(&jsonc, original).unwrap();
        fs::create_dir_all(store.app_config_dir()).unwrap();
        let quota = store.app_config_dir().join(FILE);
        fs::write(&quota, b"{bad").unwrap();
        fs::set_permissions(&quota, fs::Permissions::from_mode(0o600)).unwrap();
        let bindings = [AutoBinding {
            agent_id: "reviewer".into(),
            before: Some("openai/gpt".into()),
            router: "model-router/review".into(),
            fallback: "openai/gpt".into(),
        }];
        assert_eq!(
            prepare_auto_bindings(&store, &jsonc, &bindings),
            Err(Code::SettingsInvalid)
        );
        assert_eq!(
            apply_auto_bindings(&store, &jsonc, &bindings),
            Err(Code::SettingsInvalid)
        );
        assert_eq!(fs::read(&jsonc).unwrap(), original);
    }
    #[test]
    fn confirmed_opt_in_preserves_same_route_latch() {
        let root = tempfile::tempdir().unwrap();
        let store = SettingsStore::new(
            root.path().join("home"),
            root.path().join("config"),
            Arc::new(Idle),
        );
        fs::create_dir_all(store.app_config_dir()).unwrap();
        let path = Path::new("/fixture/opencode.jsonc");
        let mut binding = AutoBinding {
            agent_id: "reviewer".into(),
            before: Some("model-router/review".into()),
            router: "model-router/review".into(),
            fallback: "openai/gpt".into(),
        };
        apply_auto_bindings(&store, path, std::slice::from_ref(&binding)).unwrap();
        with_quota(&store, |quota| {
            quota
                .files
                .get_mut(path.to_str().unwrap())
                .unwrap()
                .agents
                .get_mut("reviewer")
                .unwrap()
                .latched = true;
            Ok(())
        })
        .unwrap();
        binding.fallback = "openai/gpt-6".into();
        prepare_auto_bindings(&store, path, std::slice::from_ref(&binding)).unwrap();
        apply_auto_bindings(&store, path, &[binding]).unwrap();
        let quota = read_quota(&store).unwrap();
        let record = &quota.files[path.to_str().unwrap()].agents["reviewer"];
        assert_eq!(record.fallback_model.as_deref(), Some("openai/gpt-6"));
        assert!(record.arming.is_none());
        assert!(record.latched);
    }
    #[test]
    fn snapshot_identity_mismatch_is_not_writable_evidence() {
        let paths = CorePaths {
            config: std::path::PathBuf::from("/fixture/config.toml"),
            state: std::path::PathBuf::from("/fixture/state"),
            verified: Some(crate::paths::VerifiedTarget {
                identity: crate::services::Identity {
                    pid: 123,
                    started_at: 456,
                },
                control_addr: "127.0.0.1:19002".into(),
                data_addr: "127.0.0.1:19003".into(),
            }),
            #[cfg(debug_assertions)]
            trial: None,
            #[cfg(debug_assertions)]
            lifecycle: None,
            #[cfg(debug_assertions)]
            privacy: None,
        };
        let value = snapshot(
            "a".repeat(64).as_str(),
            "2026-11-30T00:00:00Z",
            json!([provider("a", "m", Some("2026-11-30T02:00:00Z"))]),
            json!([endpoint(
                json!([{"provider": "a", "model": "m"}]),
                json!(["m"])
            )]),
            json!([selection(None)]),
        );
        assert!(validate_snapshot(&paths, &value).is_ok());
        let mut wrong_core = value.clone();
        wrong_core["core"]["pid"] = json!(124);
        assert_eq!(
            validate_snapshot(&paths, &wrong_core),
            Err(Code::CoreIdentityMismatch)
        );
        let mut wrong_data = value;
        wrong_data["settings"]["data_addr"] = json!("127.0.0.1:19009");
        assert_eq!(
            validate_snapshot(&paths, &wrong_data),
            Err(Code::CoreIdentityMismatch)
        );
    }
    #[test]
    fn an_unrelated_open_provider_does_not_unlatch_a_route() {
        let value = snapshot(
            "a".repeat(64).as_str(),
            "2026-11-30T00:00:00Z",
            json!([
                provider("a", "m", Some("2026-11-30T02:00:00Z")),
                provider("c", "other", None)
            ]),
            json!([endpoint(
                json!([{"provider": "a", "model": "m"}]),
                json!(["m"])
            )]),
            json!([plan_selection()]),
        );
        assert_eq!(legacy_evidence(&value).verdict, Some(Verdict::Frozen));
    }
}
