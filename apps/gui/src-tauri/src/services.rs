use crate::{
    core::{CommandOutcome, CoreManager, CoreState},
    error::Code,
    manager::{recovery::bind_operation_error, LaunchTarget, ManagerError},
    paths::CorePaths,
    settings::{RouterSource, SettingsStore},
};
use serde::{Deserialize, Serialize};
use std::{
    fs,
    io::Read,
    os::{fd::AsRawFd, unix::fs::OpenOptionsExt},
    path::{Path, PathBuf},
    sync::Arc,
    time::{Duration, Instant},
};
use tauri::Manager;

#[derive(Clone, Debug, Deserialize, Serialize, PartialEq, Eq)]
pub struct Identity {
    pub pid: u32,
    pub started_at: u64,
}
#[derive(Deserialize)]
pub struct Core {
    pub pid: u32,
    pub started_at: u64,
    #[allow(dead_code)]
    pub test: bool,
}
#[derive(Clone, Deserialize, PartialEq, Eq)]
struct Instance {
    pid: u32,
    started_at: u64,
    control_addr: String,
    state_dir: PathBuf,
    #[cfg(debug_assertions)]
    #[serde(skip)]
    fixture: Option<crate::lifecycle_probe::Registry>,
}

/// The full frozen Go CoreLifecycle projection, including the embedded GateView.
#[derive(Debug, Deserialize)]
#[serde(deny_unknown_fields)]
pub(crate) struct CoreLifecycle {
    protocol: u32,
    pub identity: crate::manager::Identity,
    pub build: crate::manager::Build,
    formats: crate::manager::coordination::FormatSet,
    pub control_contract: ControlContract,
    launch_fingerprint: String,
    phase: String,
    #[serde(rename = "ready")]
    _ready: bool,
    active_requests: i64,
    active_mutations: i64,
    pending_completions: i64,
    idle_ms: i64,
    #[serde(rename = "operation_id", deserialize_with = "required_nullable")]
    _operation_id: Option<crate::manager::OperationId>,
    #[serde(
        rename = "activated_operation_id",
        deserialize_with = "required_nullable"
    )]
    _activated_operation_id: Option<crate::manager::OperationId>,
    capabilities: Vec<String>,
}

#[derive(Clone, Debug, Deserialize, Serialize, PartialEq, Eq)]
#[serde(deny_unknown_fields)]
pub struct ControlContract {
    pub snapshot: String,
    pub configuration: String,
}

// A field-local deserializer suppresses serde's implicit missing Option default.
// Explicit null is valid; derive still rejects an absent field before calling us.
fn required_nullable<'de, D: serde::Deserializer<'de>>(
    decoder: D,
) -> Result<Option<crate::manager::OperationId>, D::Error> {
    Option::<crate::manager::OperationId>::deserialize(decoder)
}

#[cfg(target_os = "macos")]
impl CoreLifecycle {
    /// Read-only idle projection for the existing-only Core handoff. The
    /// decoder rejects negative values before this is reachable; no other
    /// caller may read the raw lifecycle counters.
    pub(crate) fn idle_facts(&self) -> (bool, u64) {
        (
            self.active_requests > 0 || self.active_mutations > 0 || self.pending_completions > 0,
            u64::try_from(self.idle_ms).unwrap_or(0),
        )
    }
}

pub(crate) fn decode_lifecycle(raw: &[u8]) -> Result<CoreLifecycle, Code> {
    if raw.is_empty() || raw.len() > 64 * 1024 || !crate::manager::no_duplicate_keys(raw) {
        return Err(Code::Protocol);
    }
    let value: CoreLifecycle = serde_json::from_slice(raw).map_err(|_| Code::Protocol)?;
    value.identity.validate()?;
    value.build.validate()?;
    value.formats.validate()?;
    if value.protocol != 1
        || value.launch_fingerprint.is_empty()
        || !matches!(
            value.phase.as_str(),
            "running" | "draining" | "awaiting_activation"
        )
        || value.active_requests < 0
        || value.active_mutations < 0
        || value.pending_completions < 0
        || value.idle_ms < 0
        || !value.capabilities.iter().any(|v| v == "idle_stop")
        || value
            .capabilities
            .iter()
            .any(|v| !crate::manager::format_id(v))
        || value.control_contract.snapshot != "snapshot-v3-configured-v1"
        || value.control_contract.configuration != "configuration-v3-v1"
    {
        return Err(Code::Protocol);
    }
    Ok(value)
}

pub fn http() -> Result<reqwest::Client, Code> {
    reqwest::Client::builder()
        .no_proxy()
        .redirect(reqwest::redirect::Policy::none())
        .retry(reqwest::retry::never())
        .timeout(Duration::from_secs(3))
        .build()
        .map_err(|_| Code::Io)
}
pub async fn json(paths: &CorePaths, path: &str) -> Result<serde_json::Value, Code> {
    request_json(paths, reqwest::Method::GET, path, None).await
}

/// POST a bounded JSON body over the same authenticated loopback control
/// transport. It never follows redirects and uses the same response bound.
pub async fn post_json(
    paths: &CorePaths,
    path: &str,
    body: &serde_json::Value,
) -> Result<serde_json::Value, Code> {
    request_json(paths, reqwest::Method::POST, path, Some(body)).await
}

async fn request_json(
    paths: &CorePaths,
    method: reqwest::Method,
    path: &str,
    body: Option<&serde_json::Value>,
) -> Result<serde_json::Value, Code> {
    let addr = paths.control_addr()?;
    let token = paths.read_token()?;
    let mut request = http()?
        .request(method, format!("http://{addr}{path}"))
        .header(reqwest::header::AUTHORIZATION, token.authorization()?);
    if let Some(body) = body {
        request = request
            .header(reqwest::header::CONTENT_TYPE, "application/json")
            .body(serde_json::to_vec(body).map_err(|_| Code::ConfigInvalid)?);
    }
    let mut response = request.send().await.map_err(|_error| {
        #[cfg(test)]
        eprintln!(
            "error: snapshot_get_transport connect={} timeout={} request={} body={}",
            _error.is_connect(),
            _error.is_timeout(),
            _error.is_request(),
            _error.is_body()
        );
        Code::ConnectFailed
    })?;
    if !response.status().is_success() {
        #[cfg(test)]
        eprintln!("error: snapshot_get_status {}", response.status().as_u16());
        return Err(Code::ConnectFailed);
    }
    let mut bytes = Vec::new();
    while let Some(chunk) = response.chunk().await.map_err(|_| Code::Io)? {
        if bytes.len() + chunk.len() > 512 * 1024 {
            return Err(Code::TooLarge);
        }
        bytes.extend_from_slice(&chunk);
    }
    let value: serde_json::Value =
        serde_json::from_slice(&bytes).map_err(|_| Code::ConfigInvalid)?;
    if path == "/api/v3/snapshot" {
        if let Some(target) = &paths.verified {
            if value["core"]["pid"].as_u64() != Some(target.identity.pid as u64)
                || value["core"]["started_at"].as_u64() != Some(target.identity.started_at)
            {
                return Err(Code::CoreRunning);
            }
        }
    }
    Ok(value)
}

pub fn lock_held(path: &Path) -> Result<bool, Code> {
    let file = match fs::OpenOptions::new()
        .read(true)
        .write(true)
        .custom_flags(libc::O_NOFOLLOW | libc::O_NONBLOCK)
        .open(path)
    {
        Ok(f) => f,
        Err(e) if e.kind() == std::io::ErrorKind::NotFound => return Ok(false),
        Err(_) => return Err(Code::Io),
    };
    if !file.metadata().map_err(|_| Code::Io)?.is_file() {
        return Err(Code::Io);
    }
    if unsafe { libc::flock(file.as_raw_fd(), libc::LOCK_EX | libc::LOCK_NB) } == 0 {
        unsafe { libc::flock(file.as_raw_fd(), libc::LOCK_UN) };
        return Ok(false);
    }
    if std::io::Error::last_os_error().raw_os_error() == Some(libc::EWOULDBLOCK) {
        Ok(true)
    } else {
        Err(Code::Io)
    }
}
fn instance_dir(store: &SettingsStore) -> Result<PathBuf, Code> {
    #[cfg(debug_assertions)]
    if let Some(guard) = store.lifecycle()? {
        return Ok(guard.runtime().into());
    }
    Ok(crate::paths::data_root(store.home()))
}
fn instance_lock(store: &SettingsStore) -> Result<PathBuf, Code> {
    #[cfg(debug_assertions)]
    if store.lifecycle()?.is_some() {
        return Ok(instance_dir(store)?.join("core-instance.lock"));
    }
    Ok(instance_dir(store)?.join("instance.lock"))
}
fn instance(store: &SettingsStore) -> Result<Instance, Code> {
    instance_optional(store)?.ok_or(Code::Io)
}
fn instance_optional(store: &SettingsStore) -> Result<Option<Instance>, Code> {
    #[cfg(debug_assertions)]
    if let Some(guard) = store.lifecycle()? {
        let path = guard.runtime().join("test-instance.json");
        match fs::symlink_metadata(&path) {
            Ok(_) => {}
            Err(e) if e.kind() == std::io::ErrorKind::NotFound => return Ok(None),
            Err(_) => return Err(Code::Io),
        }
        let r = guard.registry(&guard.read(&path, 16384)?)?;
        return Ok(Some(Instance {
            pid: r.pid,
            started_at: r.started_at,
            control_addr: r.control_addr.clone(),
            state_dir: r.state_dir.clone(),
            fixture: Some(r),
        }));
    }
    let mut raw = Vec::new();
    let file = match crate::paths::open_private(&instance_dir(store)?.join("instance.json")) {
        Ok(file) => file,
        Err(e) if e.kind() == std::io::ErrorKind::NotFound => return Ok(None),
        Err(_) => return Err(Code::Io),
    };
    file.take(16385)
        .read_to_end(&mut raw)
        .map_err(|_| Code::Io)?;
    if raw.len() > 16384 {
        return Err(Code::TooLarge);
    }
    serde_json::from_slice(&raw)
        .map(Some)
        .map_err(|_| Code::ConfigInvalid)
}
pub(crate) fn before_deadline(deadline: Instant) -> Result<(), Code> {
    if Instant::now() >= deadline {
        Err(Code::Timeout)
    } else {
        Ok(())
    }
}

/// A private native capture, never serialized or supplied by a renderer.
pub(crate) struct ContractTarget {
    instance: Instance,
    paths: CorePaths,
    lock_identity: (u64, u64),
    pub(crate) token: crate::paths::Token,
}
impl ContractTarget {
    pub(crate) fn address(&self) -> &str {
        &self.instance.control_addr
    }
    pub(crate) fn same(&self, other: &Self) -> Result<bool, Code> {
        Ok(self.instance == other.instance
            && self.paths == other.paths
            && self.lock_identity == other.lock_identity
            && self.token.authorization()? == other.token.authorization()?)
    }
}

pub(crate) fn capture_contract_target(
    store: &SettingsStore,
    status: &crate::manager::ManagerStatus,
    deadline: Instant,
) -> Result<ContractTarget, Code> {
    use std::os::unix::fs::MetadataExt;
    before_deadline(deadline)?;
    if !status.core.running() {
        return Err(Code::CoreIdentityUnverified);
    }
    let target = status
        .launch_target
        .as_ref()
        .ok_or(Code::CoreIdentityUnverified)?;
    let selected = store.selected_settings_for_proof()?;
    before_deadline(deadline)?;
    let paths = store.paths_for(&selected)?;
    if paths.config != Path::new(&target.config_path) || paths.state != Path::new(&target.state_dir)
    {
        return Err(Code::CoreIdentityMismatch);
    }
    let lock_path = instance_lock(store)?;
    let lock = crate::paths::open_private(&lock_path).map_err(|_| Code::Io)?;
    before_deadline(deadline)?;
    let meta = lock.metadata().map_err(|_| Code::Io)?;
    if !lock_held(&lock_path)? {
        return Err(Code::CoreIdentityUnverified);
    }
    before_deadline(deadline)?;
    let instance = instance(store)?;
    #[cfg(debug_assertions)]
    if let Some(guard) = store.lifecycle()? {
        guard.registry_build(
            instance
                .fixture
                .as_ref()
                .ok_or(Code::CoreIdentityUnverified)?,
            status
                .core
                .build
                .as_ref()
                .ok_or(Code::CoreIdentityUnverified)?,
        )?;
    }
    before_deadline(deadline)?;
    let identity = status
        .core
        .identity
        .as_ref()
        .ok_or(Code::CoreIdentityUnverified)?;
    if instance.pid != identity.pid
        || instance.started_at != identity.started_at as u64
        || !instance.state_dir.is_absolute()
        || instance.state_dir != paths.state
        || crate::paths::loopback_addr(&instance.control_addr)? != paths.control_addr()?
    {
        return Err(Code::CoreIdentityMismatch);
    }
    before_deadline(deadline)?;
    let token = paths.read_token()?;
    before_deadline(deadline)?;
    Ok(ContractTarget {
        instance,
        paths,
        lock_identity: (meta.dev(), meta.ino()),
        token,
    })
}

struct PreparedDiscovery {
    instance: Instance,
    token: crate::paths::Token,
}

/// The synchronous part of discovery (instance files, token, and later the
/// authority read in `get`) must never run on the async/UI executor. Callers
/// pass this through `spawn_blocking`.
fn prepare_discovery(store: &SettingsStore) -> Result<Option<PreparedDiscovery>, Code> {
    if !lock_held(&instance_lock(store)?)? {
        return Ok(None);
    }
    let instance = instance(store)?;
    let port: u16 = instance
        .control_addr
        .strip_prefix("127.0.0.1:")
        .ok_or(Code::ConfigInvalid)?
        .parse()
        .map_err(|_| Code::ConfigInvalid)?;
    if port < 1024 || instance.control_addr != format!("127.0.0.1:{port}") {
        return Err(Code::ConfigInvalid);
    }
    #[cfg(debug_assertions)]
    let token = if let Some(guard) = store.lifecycle()? {
        crate::paths::parse_token(guard.read(&instance.state_dir.join("control-token"), 43)?)?
    } else {
        crate::paths::read_token(&instance.state_dir)?
    };
    #[cfg(not(debug_assertions))]
    let token = crate::paths::read_token(&instance.state_dir)?;
    Ok(Some(PreparedDiscovery { instance, token }))
}

fn adopt_discovery(
    store: &SettingsStore,
    found: Instance,
    snapshot: serde_json::Value,
) -> Result<(), Code> {
    if snapshot["core"]["pid"].as_u64() != Some(found.pid as u64)
        || snapshot["core"]["started_at"].as_u64() != Some(found.started_at)
    {
        return Err(Code::CoreRunning);
    }
    let config = snapshot["settings"]["config_path"]
        .as_str()
        .ok_or(Code::ConfigInvalid)?;
    if !Path::new(config).is_absolute() {
        return Err(Code::ConfigInvalid);
    }
    let current = instance(store)?;
    #[cfg(debug_assertions)]
    if let Some(guard) = store.lifecycle()? {
        let r = found.fixture.as_ref().ok_or(Code::CoreIdentityUnverified)?;
        if snapshot["core"]["test"] != true || current != found {
            return Err(Code::CoreIdentityMismatch);
        }
        let settings = store.selected_settings()?;
        guard.settings(&settings)?;
        if snapshot["settings"]["config_path"].as_str() != settings.config_path.as_deref()
            || snapshot["core"]["version"] != r.version
            || snapshot["core"]["commit"] != r.commit
        {
            return Err(Code::CoreIdentityMismatch);
        }
    }
    if current.pid != found.pid || current.started_at != found.started_at {
        return Err(Code::CoreRunning);
    }
    // Discovery owns the live external instance facts it just verified. Reading
    // the persisted selection keeps adoption observe-only: it never recovers or
    // spawns a manager to adopt the Core it already found.
    let mut settings = store.selected_settings()?;
    settings.config_path = Some(config.into());
    settings.state_dir = Some(found.state_dir.to_string_lossy().into());
    let mut paths = store.paths_for(&settings)?;
    paths.verified = Some(crate::paths::VerifiedTarget {
        identity: Identity {
            pid: found.pid,
            started_at: found.started_at,
        },
        control_addr: found.control_addr,
        data_addr: crate::paths::loopback_addr(
            snapshot["settings"]["data_addr"]
                .as_str()
                .ok_or(Code::ConfigInvalid)?,
        )?,
    });
    store.adopt_reserved(paths)?;
    Ok(())
}

pub async fn discover(store: Arc<SettingsStore>) -> Result<bool, Code> {
    #[cfg(debug_assertions)]
    let fixture = store.lifecycle()?.is_some();
    #[cfg(not(debug_assertions))]
    let fixture = false;
    if std::env::var("ROUTER_TEST_INSTANCE").as_deref() == Ok("1") && !fixture {
        return Ok(false);
    }
    // Reserve is only an atomic flag; the file/IPC work below is offloaded.
    let _operation = store.reserve()?;
    let capture = store.clone();
    let Some(prepared) = tauri::async_runtime::spawn_blocking(move || prepare_discovery(&capture))
        .await
        .map_err(|_| Code::Io)??
    else {
        return Ok(false);
    };
    let mut response = http()?
        .get(format!(
            "http://{}/api/v3/snapshot",
            prepared.instance.control_addr
        ))
        .header(
            reqwest::header::AUTHORIZATION,
            prepared.token.authorization()?,
        )
        .send()
        .await
        .map_err(|_| Code::ConnectFailed)?;
    if !response.status().is_success() {
        return Err(Code::ConnectFailed);
    }
    let mut raw = Vec::new();
    while let Some(chunk) = response.chunk().await.map_err(|_| Code::Io)? {
        if raw.len() + chunk.len() > 512 * 1024 {
            return Err(Code::TooLarge);
        }
        raw.extend_from_slice(&chunk);
    }
    let snapshot: serde_json::Value =
        serde_json::from_slice(&raw).map_err(|_| Code::ConfigInvalid)?;
    let capture = store.clone();
    tauri::async_runtime::spawn_blocking(move || {
        adopt_discovery(&capture, prepared.instance, snapshot)
    })
    .await
    .map_err(|_| Code::Io)??;
    Ok(true)
}
#[derive(Debug, Serialize)]
#[serde(tag = "kind", rename_all = "snake_case")]
pub enum ManageResult {
    Completed { state: CoreState },
    ConfirmationRequired { inflight: u64 },
}
fn stop_target(
    s: &serde_json::Value,
    expected: &Identity,
    paths: &CorePaths,
) -> Result<Core, Code> {
    let c: Core = serde_json::from_value(s["core"].clone()).map_err(|_| Code::ConfigInvalid)?;
    if c.pid != expected.pid || c.started_at != expected.started_at {
        return Err(Code::CoreRunning);
    }
    if s["settings"]["config_path"].as_str() != paths.config.to_str()
        || s["settings"]["control_addr"].as_str() != Some(&paths.control_addr()?)
    {
        return Err(Code::CoreRunning);
    }
    Ok(c)
}
#[tauri::command]
pub async fn core_manage(
    app: tauri::AppHandle,
    expected: Identity,
    restart: bool,
    confirmed_inflight: Option<u64>,
) -> Result<ManageResult, ManagerError> {
    let settings = app.state::<Arc<SettingsStore>>().inner().clone();
    let core = app.state::<Arc<CoreManager>>().inner().clone();
    // Authority observation is synchronous IPC; keep it off the async/UI
    // executor. The renderer presents unknown until the ready path arrives.
    let capture = settings.clone();
    let paths = tauri::async_runtime::spawn_blocking(move || capture.core_paths())
        .await
        .map_err(|_| ManagerError::new(Code::Io))?
        .map_err(ManagerError::from)?;
    let snapshot = json(&paths, "/api/v3/snapshot").await.map_err(|code| {
        if matches!(code, Code::ConnectFailed | Code::Timeout) {
            ManagerError::new(Code::CoreIdentityUnverified)
        } else {
            ManagerError::new(code)
        }
    })?;
    let _core_facts = stop_target(&snapshot, &expected, &paths).map_err(ManagerError::from)?;
    let inflight = snapshot["status"]["inflight_requests"]
        .as_u64()
        .ok_or_else(|| ManagerError::new(Code::ConfigInvalid))?;
    if inflight > 0 && confirmed_inflight != Some(inflight) {
        return Ok(ManageResult::ConfirmationRequired { inflight });
    }
    let confirmed = inflight == 0 || confirmed_inflight == Some(inflight);
    tauri::async_runtime::spawn_blocking(move || {
        manage_blocking(&settings, &core, &paths, &expected, restart, confirmed)
    })
    .await
    .map_err(|_| ManagerError::new(Code::Io))?
}

/// All manager IPC and waiting happens off the async executor. The captured
/// config/state/identity from the verified snapshot is the only external target
/// transferred to the manager; normal renderer configuration still uses the
/// guarded typed action.
fn manage_blocking(
    store: &SettingsStore,
    core: &CoreManager,
    captured: &CorePaths,
    expected: &Identity,
    restart: bool,
    confirmed: bool,
) -> Result<ManageResult, ManagerError> {
    let _operation = store.reserve().map_err(ManagerError::from)?;
    if !confirmed {
        return Err(ManagerError::new(Code::InvalidRequest));
    }
    let status = core.recover_then_observe()?;
    let managed = status.core.running();
    let external = !managed && status.core.protected_uncertainty();
    if (!managed && !external) || !status.identity_matches(expected.pid, expected.started_at) {
        return Err(ManagerError::new(Code::CoreIdentityUnverified));
    }
    let desired = desired_target(store, core, captured, expected, restart)?;
    // The identity checked at the verified HTTP snapshot must survive every
    // later status/config step. A replacement instance is never stopped with
    // the old confirmation.
    if !desired
        .status
        .identity_matches(expected.pid, expected.started_at)
    {
        return Err(ManagerError::new(Code::CoreIdentityMismatch));
    }
    let current = if desired.transfer {
        core.runtime_configure(expected, &desired.status, &desired.target)?
    } else {
        desired.status
    };
    if !current.identity_matches(expected.pid, expected.started_at) {
        return Err(ManagerError::new(Code::CoreIdentityMismatch));
    }
    let candidate = desired.target.candidate_id.clone();
    if restart {
        let id = crate::manager::OperationId::random().map_err(ManagerError::from)?;
        let identity = current
            .core
            .identity
            .clone()
            .filter(|_| current.identity_matches(expected.pid, expected.started_at))
            .ok_or(ManagerError::new(Code::CoreIdentityUnverified))?;
        let reply = core.restart_now(
            id.clone(),
            current.revision.clone(),
            identity,
            candidate,
            true,
        )?;
        if reply.error.is_some() {
            return Err(ManagerError::from_reply(&reply));
        }
        let outcome = core.wait_command(&id, Duration::from_secs(40))?;
        if !outcome.completed() {
            return Err(outcome.into_error());
        }
        // Completion is already proven by the terminal status above: cleanup
        // failure still names that accepted operation, and the terminal status
        // (not a fresh state query) is the returned state.
        clear_verified_target(store, outcome.status.launch_target.as_ref())
            .map_err(|error| bind_operation_error(error, &outcome.operation_id))?;
        return Ok(ManageResult::Completed {
            state: core.project(&outcome.status),
        });
    }
    let reply = core.stop_expected(expected, true)?;
    if reply.error.is_some() {
        return Err(ManagerError::from_reply(&reply));
    }
    let operation_id = match &reply.result {
        Some(crate::manager::ReplyResult::Accepted(value)) => value.operation_id.clone(),
        _ => reply.id.clone(),
    };
    let status = core.wait_stopped(&operation_id, expected, Duration::from_secs(40))?;
    clear_verified_target(store, status.launch_target.as_ref())
        .map_err(|error| bind_operation_error(error, &operation_id))?;
    Ok(ManageResult::Completed {
        state: core.project(&status),
    })
}

/// Explicit stop-and-quit against the real verified captured target. A fresh
/// external Core first transfers its captured config/state paths to the manager,
/// then the manager's same-ID C8 stop receipt is observed. No default paths,
/// stale cache or recovery spawn may stand in for that target.
#[cfg(test)]
pub(crate) fn quit_blocking(
    store: &SettingsStore,
    core: &CoreManager,
    captured: &CorePaths,
) -> Result<Option<CommandOutcome>, ManagerError> {
    quit_blocking_within(store, core, captured, crate::core::STOP_RECEIPT_BUDGET)
}

pub(crate) fn quit_blocking_within(
    store: &SettingsStore,
    core: &CoreManager,
    captured: &CorePaths,
    budget: Duration,
) -> Result<Option<CommandOutcome>, ManagerError> {
    let _operation = store.reserve().map_err(ManagerError::from)?;
    // Quit observes authority directly; it never spawns a manager just to stop.
    let status = core.quit_status()?;
    if let Some(manual) = &status.manual_stop {
        if !CoreManager::confirmed_stop(&status, &manual.operation_id) {
            // A restart or an unclassifiable active intent may leave a new Core
            // running after this GUI exits.
            return Err(Code::TransactionBusy.into());
        }
        return Ok(Some(CommandOutcome {
            operation_id: manual.operation_id.clone(),
            state: "completed".into(),
            result_code: Some(crate::core::STOP_RECEIPT.into()),
            status,
        }));
    }
    if !status.core.running() && !status.core.protected_uncertainty() {
        return Ok(None);
    }
    let identity = status
        .core
        .identity
        .clone()
        .ok_or(ManagerError::new(Code::CoreIdentityUnverified))?;
    let expected = Identity {
        pid: identity.pid,
        started_at: u64::try_from(identity.started_at)
            .map_err(|_| ManagerError::new(Code::CoreIdentityUnverified))?,
    };
    // Only an external instance needs a target transfer; a manager-owned child
    // is stopped through the manager's own live binding.
    let external = !status.core.running() && status.core.protected_uncertainty();
    let current = if external {
        let matching_target = status.launch_target.as_ref().is_some_and(|target| {
            std::path::Path::new(&target.config_path) == captured.config
                && std::path::Path::new(&target.state_dir) == captured.state
        });
        if !matching_target {
            // A fresh external target transfer must be based on the real
            // verified captured paths/identity, never the manager's defaults.
            let verified = captured
                .verified
                .as_ref()
                .ok_or(ManagerError::new(Code::CoreIdentityUnverified))?;
            if verified.identity != expected {
                return Err(ManagerError::new(Code::CoreIdentityMismatch));
            }
        }
        let desired = desired_target_from(store, core, captured, &expected, false, &status, true)?;
        if desired.transfer {
            core.runtime_configure(&expected, &desired.status, &desired.target)?
        } else {
            desired.status
        }
    } else {
        status
    };
    if !current.identity_matches(expected.pid, expected.started_at) {
        return Err(ManagerError::new(Code::CoreIdentityMismatch));
    }
    if current.manual_stop.is_some() {
        return Err(Code::TransactionBusy.into());
    }
    let identity = current
        .core
        .identity
        .clone()
        .ok_or(ManagerError::new(Code::CoreIdentityUnverified))?;
    let operation_id = core.submit_stop_observed(&current, identity)?;
    core.wait_stop_receipt_within(&operation_id, budget)
        .map(Some)
}

/// Clear the GUI-side verified target after a completed stop/restart. The
/// terminal command status already carries the manager's authoritative target,
/// so this never issues a fresh authority observation that could fail and erase
/// a completion the manager already reported.
fn clear_verified_target(
    store: &SettingsStore,
    target: Option<&LaunchTarget>,
) -> Result<(), ManagerError> {
    let settings = store.selected_settings().map_err(ManagerError::from)?;
    let mut paths = store.paths_for(&settings).map_err(ManagerError::from)?;
    if let Some(target) = target {
        paths.config = PathBuf::from(&target.config_path);
        paths.state = PathBuf::from(&target.state_dir);
    }
    paths.verified = None;
    store.adopt_reserved(paths).map_err(ManagerError::from)
}

struct DesiredTarget {
    target: LaunchTarget,
    status: crate::manager::ManagerStatus,
    /// A target transfer is only needed when the manager has no target for the
    /// captured paths. A same-path restart candidate change is published by the
    /// restart intent at the stopped boundary, never by `configure_target` while
    /// the source Core still runs.
    transfer: bool,
}

fn desired_target(
    store: &SettingsStore,
    core: &CoreManager,
    captured: &CorePaths,
    expected: &Identity,
    restart: bool,
) -> Result<DesiredTarget, ManagerError> {
    let status = core.recover_then_observe()?;
    desired_target_from(store, core, captured, expected, restart, &status, false)
}

/// `quit` selects the quit-owned settings and revision reads. Both are the same
/// one-observation values, but quit never recovers authority, spawns a manager
/// or rebases the expected revision while preparing its exit target.
fn desired_target_from(
    store: &SettingsStore,
    core: &CoreManager,
    captured: &CorePaths,
    expected: &Identity,
    restart: bool,
    status: &crate::manager::ManagerStatus,
    quit: bool,
) -> Result<DesiredTarget, ManagerError> {
    let settings = if quit {
        store.quit_runtime_settings()
    } else {
        store.runtime_settings()
    }
    .map_err(ManagerError::from)?;
    let status = status.clone();
    if !status.identity_matches(expected.pid, expected.started_at) {
        return Err(ManagerError::new(Code::CoreIdentityMismatch));
    }
    let matching = status.launch_target.clone().filter(|target| {
        std::path::Path::new(&target.config_path) == captured.config
            && std::path::Path::new(&target.state_dir) == captured.state
    });
    if let Some(current) = matching {
        if !restart {
            return Ok(DesiredTarget {
                target: current,
                status,
                transfer: false,
            });
        }
        // A live target stays on A through the stop. For a selected App build
        // change, prepare the approved B candidate and let `restart_now` publish
        // it atomically once the source instance has exited.
        let runtime = core.runtime().ok_or(ManagerError::new(Code::Unsupported))?;
        let (candidate_id, status) = if current.source == "bundled" {
            let prepared = runtime.prepare_candidate(Some(&status.revision))?;
            (prepared.candidate_id, prepared.status)
        } else {
            (current.candidate_id.clone(), status)
        };
        return Ok(DesiredTarget {
            target: LaunchTarget {
                candidate_id,
                ..current
            },
            status,
            transfer: false,
        });
    }
    let runtime = core.runtime().ok_or(ManagerError::new(Code::Unsupported))?;
    let (candidate_id, status) = match settings.router_source {
        RouterSource::Custom => {
            let revision = crate::core::settings_revision(&settings).map_err(ManagerError::from)?;
            let registered =
                runtime.register_custom(&settings.router_path, revision, &status.revision)?;
            let completed = if quit {
                core.quit_status_at_revision(&registered.completed_revision)
            } else {
                core.status_at_revision(&registered.completed_revision)
            }
            .map_err(|error| bind_operation_error(error, &registered.operation_id))?;
            (registered.candidate.candidate_id, completed)
        }
        RouterSource::Bundled => {
            let prepared = runtime.prepare_candidate(Some(&status.revision))?;
            (prepared.candidate_id, prepared.status)
        }
    };
    Ok(DesiredTarget {
        target: LaunchTarget {
            config_path: captured.config.to_string_lossy().into_owned(),
            state_dir: captured.state.to_string_lossy().into_owned(),
            source: match settings.router_source {
                RouterSource::Bundled => "bundled",
                RouterSource::Custom => "custom",
            }
            .into(),
            candidate_id,
        },
        status,
        transfer: true,
    })
}

#[tauri::command]
pub async fn service_logs(
    settings: tauri::State<'_, Arc<SettingsStore>>,
) -> Result<serde_json::Value, Code> {
    let capture = settings.inner().clone();
    let paths = tauri::async_runtime::spawn_blocking(move || capture.core_paths())
        .await
        .map_err(|_| Code::Io)??;
    json(&paths, "/api/v3/core/logs?tail=200").await
}
#[tauri::command]
pub async fn service_health(
    settings: tauri::State<'_, Arc<SettingsStore>>,
) -> Result<&'static str, Code> {
    health(&settings.inner().clone()).await
}
async fn health(store: &Arc<SettingsStore>) -> Result<&'static str, Code> {
    let _operation = store.reserve()?;
    let capture = store.clone();
    let paths = tauri::async_runtime::spawn_blocking(move || capture.core_paths())
        .await
        .map_err(|_| Code::Io)??;
    let target = paths.verified.as_ref().ok_or(Code::ConfigInvalid)?;
    let addr = crate::paths::loopback_addr(&target.data_addr)?;
    if addr == paths.control_addr()? {
        return Err(Code::ConfigInvalid);
    }
    match http()?.get(format!("http://{addr}/healthz")).send().await {
        Ok(r) => Ok(if r.status().is_success() {
            "正常"
        } else {
            "异常"
        }),
        Err(_) => Ok("连不上"),
    }
}

#[cfg(test)]
pub(crate) mod tests {
    use super::*;
    use crate::settings::Settings;
    use std::{io::Write, net::TcpListener, thread};
    pub(crate) fn lifecycle_fixture() -> serde_json::Value {
        let status = crate::manager::tests_support::status_fixture("status-manual-stop.json");
        serde_json::json!({
            "protocol":1, "identity":status.core.identity, "build":status.core.build,
            "formats":{"config_toml":"config-toml-v4", "router_json":"router-json-v1",
              "credentials":"credentials-v1", "session_binding":"session-binding-v1",
              "migration_ledger_sha256":"a".repeat(64)},
            "control_contract":{"snapshot":"snapshot-v3-configured-v1","configuration":"configuration-v3-v1"},
            "launch_fingerprint":"ordinary-launch", "phase":"running", "ready":true,
            "active_requests":0,"active_mutations":0,"pending_completions":0,"idle_ms":0,
            "operation_id":null,"activated_operation_id":null,"capabilities":["idle_stop","activate"]
        })
    }

    #[test]
    fn native_lifecycle_requires_full_frozen_shape_and_nullable_presence() {
        let stable = lifecycle_fixture();
        let decode =
            |value: &serde_json::Value| decode_lifecycle(&serde_json::to_vec(value).unwrap());
        assert!(
            decode(&stable).is_ok(),
            "ordinary stable both-null producer is valid"
        );
        for key in stable.as_object().unwrap().keys() {
            let mut missing = stable.clone();
            missing.as_object_mut().unwrap().remove(key);
            assert!(decode(&missing).is_err(), "missing {key}");
            if !["operation_id", "activated_operation_id"].contains(&key.as_str()) {
                let mut null = stable.clone();
                null[key] = serde_json::Value::Null;
                assert!(decode(&null).is_err(), "null {key}");
            }
        }
        for key in ["operation_id", "activated_operation_id"] {
            for bad in [
                serde_json::json!(""),
                serde_json::json!(true),
                serde_json::json!(5),
                serde_json::json!("A".repeat(32)),
                serde_json::json!("1".repeat(31)),
                serde_json::json!({}),
            ] {
                let mut value = stable.clone();
                value[key] = bad;
                assert!(decode(&value).is_err(), "bad nullable {key}");
            }
            let mut value = stable.clone();
            value[key] = serde_json::json!("1".repeat(32));
            assert!(decode(&value).is_ok());
        }
        for key in [
            "active_requests",
            "active_mutations",
            "pending_completions",
            "idle_ms",
        ] {
            let mut value = stable.clone();
            value[key] = serde_json::json!(-1);
            assert!(decode(&value).is_err());
        }
        for key in ["identity", "build", "formats", "control_contract"] {
            let mut value = stable.clone();
            value[key]["extra"] = serde_json::json!(1);
            assert!(decode(&value).is_err(), "nested unknown {key}");
            for nested in stable[key].as_object().unwrap().keys() {
                let mut value = stable.clone();
                value[key].as_object_mut().unwrap().remove(nested);
                assert!(decode(&value).is_err(), "nested missing {key}.{nested}");
            }
        }
        let text = stable.to_string();
        let duplicate = text.replacen("\"protocol\":1", "\"protocol\":1,\"protocol\":1", 1);
        assert!(decode_lifecycle(duplicate.as_bytes()).is_err());
        let duplicate = text.replacen("\"pid\":123", "\"pid\":123,\"pid\":123", 1);
        assert!(decode_lifecycle(duplicate.as_bytes()).is_err());
    }

    #[cfg(target_os = "macos")]
    #[test]
    fn idle_facts_project_only_the_bounded_core_counters() {
        let decode = |value: &serde_json::Value| {
            decode_lifecycle(&serde_json::to_vec(value).unwrap()).unwrap()
        };
        let stable = lifecycle_fixture();
        assert_eq!(decode(&stable).idle_facts(), (false, 0));
        for key in ["active_requests", "active_mutations", "pending_completions"] {
            let mut value = stable.clone();
            value[key] = serde_json::json!(1);
            assert_eq!(decode(&value).idle_facts(), (true, 0), "{key}");
        }
        let mut value = stable.clone();
        value["idle_ms"] = serde_json::json!(30_000);
        assert_eq!(decode(&value).idle_facts(), (false, 30_000));
    }

    #[test]
    fn stop_cannot_authorize_restart_paths_from_a_different_snapshot_config() {
        let s = serde_json::json!({"core":{"pid":123,"started_at":456,"test":true},"settings":{"config_path":"/different/config"}});
        let root = tempfile::tempdir().unwrap();
        let paths = crate::paths::resolve(
            root.path(),
            &Settings {
                router_source: crate::settings::RouterSource::Custom,
                router_path: String::new(),
                config_path: None,
                state_dir: None,
                auto_start_core: false,
            },
        )
        .unwrap();
        assert_eq!(
            stop_target(
                &s,
                &Identity {
                    pid: 123,
                    started_at: 456
                },
                &paths
            )
            .map(|_| ()),
            Err(Code::CoreRunning)
        );
    }

    #[test]
    fn changed_core_identity_is_never_sent_shutdown() {
        let s = serde_json::json!({"core":{"pid":123,"started_at":456,"test":false},"settings":{"config_path":"/x","control_addr":"127.0.0.1:19002"}});
        let dir = tempfile::tempdir().unwrap();
        let settings = Settings {
            router_source: crate::settings::RouterSource::Custom,
            router_path: String::new(),
            config_path: Some("/x".into()),
            state_dir: None,
            auto_start_core: false,
        };
        let paths = crate::paths::resolve(dir.path(), &settings).unwrap();
        assert_eq!(
            stop_target(
                &s,
                &Identity {
                    pid: 123,
                    started_at: 455
                },
                &paths
            )
            .map(|_| ()),
            Err(Code::CoreRunning)
        );
    }

    #[test]
    fn health_cannot_probe_an_arbitrary_renderer_supplied_loopback_listener() {
        let listener = TcpListener::bind("127.0.0.1:0").unwrap();
        let addr = listener.local_addr().unwrap().to_string();
        let dir = tempfile::tempdir().unwrap();
        let config = dir.path().join("config.toml");
        let state = dir.path().join("state");
        fs::create_dir(&state).unwrap();
        fs::write(
            &config,
            format!("schema_version=4\n[server]\ncontrol_addr='{addr}'"),
        )
        .unwrap();
        fs::write(state.join("control-token"), "A".repeat(43)).unwrap();
        fs::set_permissions(
            state.join("control-token"),
            std::os::unix::fs::PermissionsExt::from_mode(0o600),
        )
        .unwrap();
        let store = SettingsStore::new(
            dir.path().into(),
            dir.path().join("gui"),
            Arc::new(CoreManager::new(dir.path().join("logs"))),
        );
        store
            .set(Settings {
                router_source: crate::settings::RouterSource::Custom,
                router_path: String::new(),
                config_path: Some(config.to_str().unwrap().into()),
                state_dir: Some(state.to_str().unwrap().into()),
                auto_start_core: false,
            })
            .unwrap();
        let store = Arc::new(store);
        assert_eq!(
            tauri::async_runtime::block_on(health(&store)),
            Err(Code::ConfigInvalid)
        );
        listener.set_nonblocking(true).unwrap();
        assert!(matches!(listener.accept(),Err(e) if e.kind()==std::io::ErrorKind::WouldBlock));
    }
    #[test]
    fn health_uses_verified_data_target_without_auth_or_extra_control_poll() {
        let listener = TcpListener::bind("127.0.0.1:0").unwrap();
        let data = listener.local_addr().unwrap().to_string();
        let control = TcpListener::bind("127.0.0.1:0").unwrap();
        let control_addr = control.local_addr().unwrap().to_string();
        let root = tempfile::tempdir().unwrap();
        let store = SettingsStore::new(
            root.path().into(),
            root.path().join("gui"),
            Arc::new(CoreManager::new(root.path().join("logs"))),
        );
        let mut settings = store.get().unwrap();
        settings.config_path = Some(root.path().join("config.toml").to_str().unwrap().into());
        settings.state_dir = Some(root.path().join("state").to_str().unwrap().into());
        store.set(settings).unwrap();
        let paths = store.core_paths().unwrap();
        fs::write(
            &paths.config,
            format!("schema_version=4\n[server]\ncontrol_addr='{control_addr}'"),
        )
        .unwrap();
        store.observe_snapshot(&paths,&serde_json::json!({"core":{"pid":123,"started_at":456},"settings":{"config_path":paths.config,"control_addr":control_addr,"data_addr":data}})).unwrap();
        fs::write(
            &paths.config,
            "schema_version=4\n[server]\ncontrol_addr='127.0.0.1:19002'",
        )
        .unwrap();
        let server = thread::spawn(move || {
            let (mut stream, _) = listener.accept().unwrap();
            let mut raw = vec![];
            while !raw.windows(4).any(|w| w == b"\r\n\r\n") {
                let mut b = [0; 4096];
                let n = stream.read(&mut b).unwrap();
                assert!(n > 0);
                raw.extend_from_slice(&b[..n]);
            }
            let request = String::from_utf8(raw).unwrap().to_ascii_lowercase();
            assert!(request.starts_with("get /healthz "));
            assert!(!request.contains("authorization:"));
            stream
                .write_all(
                    b"HTTP/1.1 204 No Content\r\nContent-Length: 0\r\nConnection: close\r\n\r\n",
                )
                .unwrap();
        });
        let store = Arc::new(store);
        assert_eq!(tauri::async_runtime::block_on(health(&store)), Ok("正常"));
        server.join().unwrap();
        control.set_nonblocking(true).unwrap();
        assert!(matches!(control.accept(),Err(e) if e.kind()==std::io::ErrorKind::WouldBlock));
    }

    #[derive(Default)]
    struct RecordingOwnership {
        observed_on: std::sync::Mutex<Option<std::thread::ThreadId>>,
    }

    impl crate::settings::CoreOwnership for RecordingOwnership {
        fn with_running(
            &self,
            update: &mut dyn FnMut(bool) -> Result<(), ManagerError>,
        ) -> Result<(), ManagerError> {
            update(false)
        }

        fn observe(&self) -> Result<Option<crate::settings::AuthorityObservation>, ManagerError> {
            *self.observed_on.lock().unwrap() = Some(std::thread::current().id());
            Ok(None)
        }
    }

    #[test]
    fn health_reads_authority_on_a_blocking_worker_not_the_async_caller() {
        let root = tempfile::tempdir().unwrap();
        let ownership = Arc::new(RecordingOwnership::default());
        let store = SettingsStore::new(
            root.path().into(),
            root.path().join("gui"),
            ownership.clone(),
        );
        store
            .set(crate::settings::Settings {
                router_source: crate::settings::RouterSource::Bundled,
                router_path: String::new(),
                config_path: Some(
                    root.path()
                        .join("config.toml")
                        .to_string_lossy()
                        .into_owned(),
                ),
                state_dir: Some(root.path().join("state").to_string_lossy().into_owned()),
                auto_start_core: false,
            })
            .unwrap();
        *ownership.observed_on.lock().unwrap() = None;
        let caller = std::thread::current().id();
        let store = Arc::new(store);
        assert_eq!(
            tauri::async_runtime::block_on(health(&store)),
            Err(Code::ConfigInvalid)
        );
        let observed_on = ownership
            .observed_on
            .lock()
            .unwrap()
            .expect("authority read happened");
        assert_ne!(
            observed_on, caller,
            "authority IPC must not block the async/UI caller"
        );
    }
}

#[cfg(test)]
mod discovery_tests {
    use super::*;
    use crate::manager::{
        tests_support::Fixture, AutoPolicy, Build, CoreStatus, ManagerStatus, Method, Reply,
        ReplyResult, Revision, StatusReply,
    };
    use std::{
        io::{Read, Write},
        net::TcpListener,
        os::{fd::AsRawFd, unix::fs::PermissionsExt},
        sync::{Arc, Mutex},
        thread,
    };

    struct RecordingOwnership {
        inner: Arc<CoreManager>,
        observed_on: Mutex<Option<std::thread::ThreadId>>,
    }

    impl crate::settings::CoreOwnership for RecordingOwnership {
        fn with_running(
            &self,
            update: &mut dyn FnMut(bool) -> Result<(), ManagerError>,
        ) -> Result<(), ManagerError> {
            self.inner.with_running(update)
        }

        fn observe(&self) -> Result<Option<crate::settings::AuthorityObservation>, ManagerError> {
            *self.observed_on.lock().unwrap() = Some(std::thread::current().id());
            self.inner.observe()
        }

        fn candidate_path(&self, candidate_id: &str) -> Option<std::path::PathBuf> {
            self.inner.candidate_path(candidate_id)
        }

        fn configure(
            &self,
            expected: Option<&Revision>,
            previous: &crate::settings::Settings,
            next: &crate::settings::Settings,
        ) -> Result<(), ManagerError> {
            self.inner.configure(expected, previous, next)
        }
    }

    fn manager_status(target: Option<LaunchTarget>, revision: u64) -> ManagerStatus {
        ManagerStatus {
            revision: Revision::from_u64(revision),
            manager_build: Build {
                version: "manager".into(),
                commit: "1".repeat(40),
                code_sha256: "2".repeat(64),
                binary_sha256: "3".repeat(64),
                build_id: format!("{}-{}", "1".repeat(40), "3".repeat(64)),
            },
            core: CoreStatus {
                state: "absent".into(),
                identity: None,
                build: None,
            },
            launch_target: target,
            candidate: None,
            job: None,
            recent_commands: vec![],
            auto_policy: AutoPolicy { enabled: false },
            skipped_candidates: vec![],
            manual_stop: None,
        }
    }

    #[test]
    fn discovery_adoption_survives_no_authority_target_and_invalidates_on_replacement() {
        let home = tempfile::tempdir().unwrap();
        let state = home.path().join("adopted-state");
        fs::create_dir_all(&state).unwrap();
        fs::set_permissions(&state, fs::Permissions::from_mode(0o700)).unwrap();
        fs::write(state.join("control-token"), "A".repeat(43)).unwrap();
        fs::set_permissions(
            state.join("control-token"),
            fs::Permissions::from_mode(0o600),
        )
        .unwrap();
        let config = home.path().join("adopted-config.toml");
        fs::write(
            &config,
            "schema_version=4
",
        )
        .unwrap();
        let listener = TcpListener::bind("127.0.0.1:0").unwrap();
        let control_addr = listener.local_addr().unwrap().to_string();
        let data_listener = TcpListener::bind("127.0.0.1:0").unwrap();
        let data_addr = data_listener.local_addr().unwrap().to_string();
        drop(data_listener);
        let body = serde_json::json!({
            "core": {"pid": 123, "started_at": 456},
            "settings": {
                "config_path": config.to_string_lossy(),
                "control_addr": control_addr,
                "data_addr": data_addr
            },
            "status": {"inflight_requests": 0}
        })
        .to_string();
        let captured_body = body.clone();
        let server = thread::spawn(move || {
            let (mut stream, _) = listener.accept().unwrap();
            let mut raw = vec![0; 8192];
            let _ = stream.read(&mut raw).unwrap();
            write!(
                stream,
                "HTTP/1.1 200 OK
Content-Length: {}
Connection: close

{}",
                captured_body.len(),
                captured_body
            )
            .unwrap();
        });
        let instance_dir = crate::paths::data_root(home.path());
        fs::create_dir_all(&instance_dir).unwrap();
        let instance = serde_json::json!({
            "pid": 123,
            "started_at": 456,
            "control_addr": control_addr,
            "state_dir": state.to_string_lossy()
        });
        let instance_path = instance_dir.join("instance.json");
        fs::write(&instance_path, serde_json::to_vec(&instance).unwrap()).unwrap();
        fs::set_permissions(&instance_path, fs::Permissions::from_mode(0o600)).unwrap();
        let lock_path = instance_dir.join("instance.lock");
        let lock = fs::OpenOptions::new()
            .create(true)
            .truncate(false)
            .read(true)
            .write(true)
            .open(&lock_path)
            .unwrap();
        assert_eq!(unsafe { libc::flock(lock.as_raw_fd(), libc::LOCK_EX) }, 0);

        let target_a = LaunchTarget {
            config_path: config.to_string_lossy().into_owned(),
            state_dir: state.to_string_lossy().into_owned(),
            source: "bundled".into(),
            candidate_id: "candidate-a".into(),
        };
        let target_b = LaunchTarget {
            config_path: home
                .path()
                .join("b/config.toml")
                .to_string_lossy()
                .into_owned(),
            state_dir: home.path().join("b/state").to_string_lossy().into_owned(),
            source: "bundled".into(),
            candidate_id: "candidate-b".into(),
        };
        let current = Arc::new(Mutex::new((10u64, None::<LaunchTarget>)));
        let captured = current.clone();
        let fixture = Fixture::start(move |request| {
            if request.method == Method::Status {
                let (revision, target) = captured.lock().unwrap().clone();
                return Reply::success(
                    request.id.clone(),
                    ReplyResult::Status(StatusReply {
                        kind: "status".into(),
                        status: manager_status(target, revision),
                    }),
                );
            }
            panic!("adoption reads never mutate: {:?}", request.method);
        });
        let core = Arc::new(CoreManager::with_client(fixture.client()));
        let ownership = Arc::new(RecordingOwnership {
            inner: core,
            observed_on: Mutex::new(None),
        });
        let store = Arc::new(SettingsStore::new(
            home.path().into(),
            home.path().join("gui"),
            ownership.clone(),
        ));
        assert_eq!(
            tauri::async_runtime::block_on(discover(store.clone())),
            Ok(true),
            "real discovery adopts the running external instance"
        );
        assert!(
            ownership.observed_on.lock().unwrap().is_none(),
            "discovery adopts the instance it verified; it never reads or recovers manager authority"
        );
        let adopted = store.core_paths().unwrap();
        assert_eq!(adopted.config, config);
        assert_eq!(adopted.state, state);
        assert_eq!(adopted.verified.as_ref().unwrap().identity.pid, 123);

        // An authoritative replacement now exists: the old adoption is
        // invalidated without touching the replacement paths.
        *current.lock().unwrap() = (11, Some(target_b.clone()));
        let replacement = store.core_paths().unwrap();
        assert_eq!(
            replacement.config,
            std::path::PathBuf::from(&target_b.config_path)
        );
        assert_eq!(
            replacement.state,
            std::path::PathBuf::from(&target_b.state_dir)
        );
        assert!(replacement.verified.is_none());
        let _ = target_a;
        server.join().unwrap();
        unsafe { libc::flock(lock.as_raw_fd(), libc::LOCK_UN) };
    }
}

#[cfg(test)]
mod manage_tests {
    use super::*;
    use crate::{
        manager::{
            bootstrap::{fixture_app, write_candidate_exact},
            ManagerPaths, ReplyResult, Runtime,
        },
        settings::Settings,
    };
    use std::{
        fs,
        os::unix::fs::PermissionsExt,
        sync::{Arc, Mutex},
    };

    struct Flow {
        revision: u64,
        core: crate::manager::CoreStatus,
        target: Option<LaunchTarget>,
        candidate: Option<crate::manager::CandidateStatus>,
        receipts: Vec<crate::manager::CommandReceipt>,
        build: crate::manager::Build,
    }

    fn status(request: &crate::manager::Request, flow: &Flow) -> crate::manager::Reply {
        crate::manager::Reply::success(
            request.id.clone(),
            ReplyResult::Status(crate::manager::StatusReply {
                kind: "status".into(),
                status: crate::manager::ManagerStatus {
                    revision: crate::manager::Revision::from_u64(flow.revision),
                    manager_build: crate::manager::Build {
                        version: "manager".into(),
                        commit: "1".repeat(40),
                        code_sha256: "2".repeat(64),
                        binary_sha256: "3".repeat(64),
                        build_id: format!("{}-{}", "1".repeat(40), "3".repeat(64)),
                    },
                    core: flow.core.clone(),
                    launch_target: flow.target.clone(),
                    candidate: flow.candidate.clone(),
                    job: None,
                    recent_commands: flow.receipts.clone(),
                    auto_policy: crate::manager::AutoPolicy { enabled: false },
                    skipped_candidates: vec![],
                    manual_stop: None,
                },
            }),
        )
    }

    fn accepted(request: &crate::manager::Request, revision: u64) -> crate::manager::Reply {
        crate::manager::Reply::success(
            request.id.clone(),
            ReplyResult::Accepted(crate::manager::CommandAccepted {
                kind: "accepted".into(),
                operation_id: request.id.clone(),
                accepted_revision: crate::manager::Revision::from_u64(revision),
            }),
        )
    }

    fn store_with_core(
        home: &std::path::Path,
        app: &std::path::Path,
        core: Arc<CoreManager>,
    ) -> SettingsStore {
        let store = SettingsStore::new(home.into(), home.join("gui"), core)
            .with_executable(app.join("Contents/MacOS/sluice-gui"));
        let _ = Settings {
            router_source: RouterSource::Bundled,
            router_path: String::new(),
            config_path: None,
            state_dir: None,
            auto_start_core: false,
        };
        let settings = store.get().unwrap();
        store.set(settings).unwrap();
        store
    }

    #[test]
    fn stopped_configured_unverified_is_not_running_and_explicit_start_is_manager_arbitrated() {
        let home = tempfile::tempdir().unwrap();
        let app_root = tempfile::tempdir().unwrap();
        let (app, build) = fixture_app(app_root.path(), "stopped");
        let paths = ManagerPaths::for_root(home.path().join("runtime"));
        fs::create_dir_all(&paths.root).unwrap();
        fs::set_permissions(&paths.root, fs::Permissions::from_mode(0o700)).unwrap();
        let target = LaunchTarget {
            config_path: home
                .path()
                .join("config.toml")
                .to_string_lossy()
                .into_owned(),
            state_dir: home.path().join("state").to_string_lossy().into_owned(),
            source: "bundled".into(),
            candidate_id: build.build_id.clone(),
        };
        write_candidate_exact(
            &paths,
            &build,
            &fs::read(app.join("Contents/MacOS/sluice")).unwrap(),
            true,
        );
        let flow = Arc::new(Mutex::new(Flow {
            revision: 20,
            core: crate::manager::CoreStatus {
                state: "unverified".into(),
                identity: None,
                build: None,
            },
            target: Some(target),
            candidate: Some(crate::manager::CandidateStatus {
                candidate_id: build.build_id.clone(),
                build: build.clone(),
                source_build_id: "source".into(),
                state: "prepared".into(),
            }),
            receipts: vec![],
            build: build.clone(),
        }));
        let captured = flow.clone();
        let fixture = crate::manager::tests_support::Fixture::start(move |request| {
            let mut flow = captured.lock().unwrap();
            if request.method == crate::manager::Method::Status {
                return status(request, &flow);
            }
            assert_eq!(
                request.expected_revision.as_ref().unwrap().as_u64(),
                flow.revision
            );
            flow.revision += 1;
            let id = request.id.clone();
            let mut result = String::new();
            if matches!(request.payload, crate::manager::Payload::Start { .. }) {
                flow.core = crate::manager::CoreStatus {
                    state: "verified".into(),
                    identity: Some(crate::manager::Identity {
                        pid: 555,
                        started_at: 1_700_000_000_000,
                    }),
                    build: Some(flow.build.clone()),
                };
            }
            flow.receipts = vec![crate::manager::CommandReceipt {
                id: id.clone(),
                request_digest: "a".repeat(64),
                accepted_revision: crate::manager::Revision::from_u64(flow.revision),
                state: "completed".into(),
                result_code: result.clone(),
            }];
            result.clear();
            accepted(request, flow.revision)
        });
        let runtime = Runtime::with_client(paths, home.path().to_path_buf(), fixture.client())
            .with_tools(app.join("Contents/MacOS/sluice"), app.clone());
        let core = Arc::new(CoreManager::from_runtime(runtime));
        let store = store_with_core(home.path(), &app, core.clone());
        let state = core.start(&store).unwrap();
        assert_eq!(state.kind, "running");
        assert_eq!(state.revision, "21");
        let mutations: Vec<_> = fixture
            .requests()
            .into_iter()
            .filter(|request| request.method != crate::manager::Method::Status)
            .map(|request| request.method)
            .collect();
        assert_eq!(mutations, vec![crate::manager::Method::Start]);
    }

    #[test]
    fn external_verified_stop_transfers_exact_target_then_uses_manager_stop() {
        let home = tempfile::tempdir().unwrap();
        let app_root = tempfile::tempdir().unwrap();
        let (app, build) = fixture_app(app_root.path(), "external");
        let paths = ManagerPaths::for_root(home.path().join("runtime"));
        fs::create_dir_all(&paths.root).unwrap();
        fs::set_permissions(&paths.root, fs::Permissions::from_mode(0o700)).unwrap();
        let captured = CorePaths {
            config: home.path().join("config.toml"),
            state: home.path().join("state"),
            verified: None,
            #[cfg(debug_assertions)]
            trial: None,
            #[cfg(debug_assertions)]
            lifecycle: None,
            #[cfg(debug_assertions)]
            privacy: None,
        };
        let flow = Arc::new(Mutex::new(Flow {
            revision: 30,
            core: crate::manager::CoreStatus {
                state: "unverified".into(),
                identity: Some(crate::manager::Identity {
                    pid: 777,
                    started_at: 1_700_000_000_123,
                }),
                build: None,
            },
            target: None,
            candidate: None,
            receipts: vec![],
            build: build.clone(),
        }));
        let state = flow.clone();
        let fixture = crate::manager::tests_support::Fixture::start(move |request| {
            let mut flow = state.lock().unwrap();
            if request.method == crate::manager::Method::Status {
                return status(request, &flow);
            }
            assert_eq!(
                request.expected_revision.as_ref().unwrap().as_u64(),
                flow.revision
            );
            flow.revision += 1;
            let id = request.id.clone();
            match &request.payload {
                crate::manager::Payload::PrepareCandidate { .. } => {
                    flow.candidate = Some(crate::manager::CandidateStatus {
                        candidate_id: flow.build.build_id.clone(),
                        build: flow.build.clone(),
                        source_build_id: "source".into(),
                        state: "prepared".into(),
                    });
                }
                crate::manager::Payload::ConfigureTarget {
                    config_path,
                    state_dir,
                    source,
                    candidate_id,
                } => {
                    assert_eq!(request.expected_core.as_ref().unwrap().pid, 777);
                    flow.target = Some(LaunchTarget {
                        config_path: config_path.clone(),
                        state_dir: state_dir.clone(),
                        source: source.clone(),
                        candidate_id: candidate_id.clone(),
                    });
                }
                crate::manager::Payload::Stop { .. } => {
                    flow.core = crate::manager::CoreStatus {
                        state: "absent".into(),
                        identity: None,
                        build: None,
                    };
                }
                other => panic!("unexpected {other:?}"),
            }
            flow.receipts = vec![crate::manager::CommandReceipt {
                id: id.clone(),
                request_digest: "a".repeat(64),
                accepted_revision: crate::manager::Revision::from_u64(flow.revision),
                state: "completed".into(),
                result_code: String::new(),
            }];
            accepted(request, flow.revision)
        });
        let runtime = Runtime::with_client(paths, home.path().to_path_buf(), fixture.client())
            .with_tools(app.join("Contents/MacOS/sluice"), app.clone());
        let core = Arc::new(CoreManager::from_runtime(runtime));
        let store = store_with_core(home.path(), &app, core.clone());
        let expected = Identity {
            pid: 777,
            started_at: 1_700_000_000_123,
        };
        let outcome = manage_blocking(&store, &core, &captured, &expected, false, true).unwrap();
        match outcome {
            ManageResult::Completed { state } => assert_eq!(state.kind, "none"),
            _ => panic!("unexpected confirmation"),
        }
        let requests = fixture.requests();
        let configure = requests
            .iter()
            .find(|request| request.method == crate::manager::Method::ConfigureTarget)
            .expect("initial external target transfer");
        match &configure.payload {
            crate::manager::Payload::ConfigureTarget {
                config_path,
                state_dir,
                source,
                candidate_id,
            } => {
                assert_eq!(config_path, &captured.config.to_string_lossy());
                assert_eq!(state_dir, &captured.state.to_string_lossy());
                assert_eq!(source, "bundled");
                assert_eq!(candidate_id, &build.build_id);
            }
            other => panic!("not configure: {other:?}"),
        }
        let stop = requests
            .iter()
            .find(|request| request.method == crate::manager::Method::Stop)
            .expect("manager stop");
        assert_eq!(stop.expected_core.as_ref().unwrap().pid, 777);
        assert!(!requests
            .iter()
            .any(|request| request.method == crate::manager::Method::ForceStop));
    }
    #[test]
    fn task9r3_quit_external_captured_paths() {
        let home = tempfile::tempdir().unwrap();
        let app_root = tempfile::tempdir().unwrap();
        let (app, build) = fixture_app(app_root.path(), "quit-external");
        let paths = ManagerPaths::for_root(home.path().join("runtime"));
        fs::create_dir_all(&paths.root).unwrap();
        fs::set_permissions(&paths.root, fs::Permissions::from_mode(0o700)).unwrap();
        let expected = Identity {
            pid: 777,
            started_at: 1_700_000_000_123,
        };
        let captured = CorePaths {
            config: home.path().join("captured/config.toml"),
            state: home.path().join("captured/state"),
            verified: Some(crate::paths::VerifiedTarget {
                identity: expected.clone(),
                control_addr: "127.0.0.1:41001".into(),
                data_addr: "127.0.0.1:41002".into(),
            }),
            #[cfg(debug_assertions)]
            trial: None,
            #[cfg(debug_assertions)]
            lifecycle: None,
            #[cfg(debug_assertions)]
            privacy: None,
        };
        let flow = Arc::new(Mutex::new(Flow {
            revision: 30,
            core: crate::manager::CoreStatus {
                state: "unverified".into(),
                identity: Some(crate::manager::Identity {
                    pid: expected.pid,
                    started_at: i64::try_from(expected.started_at).unwrap(),
                }),
                build: None,
            },
            target: None,
            candidate: None,
            receipts: vec![],
            build: build.clone(),
        }));
        let captured_config = captured.config.to_string_lossy().into_owned();
        let captured_state = captured.state.to_string_lossy().into_owned();
        let state = flow.clone();
        let fixture = crate::manager::tests_support::Fixture::start(move |request| {
            let mut flow = state.lock().unwrap();
            if request.method == crate::manager::Method::Status {
                return status(request, &flow);
            }
            assert_eq!(
                request.expected_revision.as_ref().unwrap().as_u64(),
                flow.revision
            );
            flow.revision += 1;
            let id = request.id.clone();
            let result_code = match &request.payload {
                crate::manager::Payload::PrepareCandidate { .. } => {
                    flow.candidate = Some(crate::manager::CandidateStatus {
                        candidate_id: flow.build.build_id.clone(),
                        build: flow.build.clone(),
                        source_build_id: "source".into(),
                        state: "prepared".into(),
                    });
                    String::new()
                }
                crate::manager::Payload::ConfigureTarget {
                    config_path,
                    state_dir,
                    source,
                    candidate_id,
                } => {
                    assert_eq!(request.expected_core.as_ref().unwrap().pid, expected.pid);
                    assert_eq!(
                        config_path, &captured_config,
                        "quit must transfer the captured config path, never the default"
                    );
                    assert_eq!(
                        state_dir, &captured_state,
                        "quit must transfer the captured state path, never the default"
                    );
                    flow.target = Some(LaunchTarget {
                        config_path: config_path.clone(),
                        state_dir: state_dir.clone(),
                        source: source.clone(),
                        candidate_id: candidate_id.clone(),
                    });
                    String::new()
                }
                crate::manager::Payload::Stop { .. } => {
                    assert_eq!(request.expected_core.as_ref().unwrap().pid, expected.pid);
                    flow.core = crate::manager::CoreStatus {
                        state: "absent".into(),
                        identity: None,
                        build: None,
                    };
                    "core_stop_requested".into()
                }
                other => panic!("unexpected {other:?}"),
            };
            flow.receipts = vec![crate::manager::CommandReceipt {
                id: id.clone(),
                request_digest: "a".repeat(64),
                accepted_revision: crate::manager::Revision::from_u64(flow.revision),
                state: "completed".into(),
                result_code,
            }];
            accepted(request, flow.revision)
        });
        let runtime = Runtime::with_client(paths, home.path().to_path_buf(), fixture.client())
            .with_tools(app.join("Contents/MacOS/sluice"), app.clone());
        let core = Arc::new(CoreManager::from_runtime(runtime));
        let store = store_with_core(home.path(), &app, core.clone());
        let outcome = quit_blocking(&store, &core, &captured)
            .unwrap()
            .expect("a verified external Core is stopped and observed");
        assert!(outcome.completed());
        assert_eq!(outcome.result_code.as_deref(), Some("core_stop_requested"));
        let requests = fixture.requests();
        let configure = requests
            .iter()
            .position(|request| request.method == crate::manager::Method::ConfigureTarget)
            .expect("verified external target transfer");
        let stop = requests
            .iter()
            .position(|request| request.method == crate::manager::Method::Stop)
            .expect("manager stop");
        assert!(configure < stop, "target transfer must precede the stop");
        assert_eq!(requests[stop].id, outcome.operation_id);
        assert!(!requests
            .iter()
            .any(|request| request.method == crate::manager::Method::ForceStop));
    }

    #[test]
    fn failed_aborted_or_timed_out_restart_receipt_is_not_reported_completed() {
        for (result_code, expected_code) in [
            ("io", Code::Io),
            ("core_restart_aborted", Code::Protocol),
            ("core_restart_timeout", Code::Timeout),
        ] {
            let home = tempfile::tempdir().unwrap();
            let app_root = tempfile::tempdir().unwrap();
            let (app, build) = fixture_app(app_root.path(), "failed-restart");
            let paths = ManagerPaths::for_root(home.path().join("runtime"));
            fs::create_dir_all(&paths.root).unwrap();
            fs::set_permissions(&paths.root, fs::Permissions::from_mode(0o700)).unwrap();
            let captured = CorePaths {
                config: home.path().join("config.toml"),
                state: home.path().join("state"),
                verified: None,
                #[cfg(debug_assertions)]
                trial: None,
                #[cfg(debug_assertions)]
                lifecycle: None,
                #[cfg(debug_assertions)]
                privacy: None,
            };
            let target = LaunchTarget {
                config_path: captured.config.to_string_lossy().into_owned(),
                state_dir: captured.state.to_string_lossy().into_owned(),
                source: "bundled".into(),
                candidate_id: build.build_id.clone(),
            };
            write_candidate_exact(
                &paths,
                &build,
                &fs::read(app.join("Contents/MacOS/sluice")).unwrap(),
                true,
            );
            let flow = Arc::new(Mutex::new(Flow {
                revision: 70,
                core: crate::manager::CoreStatus {
                    state: "verified".into(),
                    identity: Some(crate::manager::Identity {
                        pid: 818,
                        started_at: 1_700_000_000_777,
                    }),
                    build: Some(build.clone()),
                },
                target: Some(target),
                candidate: None,
                receipts: vec![],
                build: build.clone(),
            }));
            let state = flow.clone();
            let fixture = crate::manager::tests_support::Fixture::start(move |request| {
                let mut flow = state.lock().unwrap();
                if request.method == crate::manager::Method::Status {
                    return status(request, &flow);
                }
                flow.revision += 1;
                if request.method == crate::manager::Method::PrepareCandidate {
                    flow.candidate = Some(crate::manager::CandidateStatus {
                        candidate_id: flow.build.build_id.clone(),
                        build: flow.build.clone(),
                        source_build_id: "source".into(),
                        state: "prepared".into(),
                    });
                    flow.receipts = vec![crate::manager::CommandReceipt {
                        id: request.id.clone(),
                        request_digest: "a".repeat(64),
                        accepted_revision: crate::manager::Revision::from_u64(flow.revision),
                        state: "completed".into(),
                        result_code: String::new(),
                    }];
                    return accepted(request, flow.revision);
                }
                assert_eq!(request.method, crate::manager::Method::RestartNow);
                let id = request.id.clone();
                flow.receipts = vec![crate::manager::CommandReceipt {
                    id: id.clone(),
                    request_digest: "a".repeat(64),
                    accepted_revision: crate::manager::Revision::from_u64(flow.revision),
                    state: "failed".into(),
                    result_code: result_code.into(),
                }];
                accepted(request, flow.revision)
            });
            let runtime = Runtime::with_client(paths, home.path().to_path_buf(), fixture.client())
                .with_tools(app.join("Contents/MacOS/sluice"), app.clone());
            let core = Arc::new(CoreManager::from_runtime(runtime));
            let store = store_with_core(home.path(), &app, core.clone());
            let expected = Identity {
                pid: 818,
                started_at: 1_700_000_000_777,
            };
            let error =
                manage_blocking(&store, &core, &captured, &expected, true, true).unwrap_err();
            assert_eq!(error.code, expected_code, "receipt {result_code}");
            assert!(
                error.request_id.is_some(),
                "accepted restart ID is retained for {result_code}"
            );
        }
    }

    #[test]
    fn restart_never_retargets_a_replacement_core_between_identity_reads() {
        let home = tempfile::tempdir().unwrap();
        let app_root = tempfile::tempdir().unwrap();
        let (app, build) = fixture_app(app_root.path(), "replacement");
        let paths = ManagerPaths::for_root(home.path().join("runtime"));
        fs::create_dir_all(&paths.root).unwrap();
        fs::set_permissions(&paths.root, fs::Permissions::from_mode(0o700)).unwrap();
        let captured = CorePaths {
            config: home.path().join("config.toml"),
            state: home.path().join("state"),
            verified: None,
            #[cfg(debug_assertions)]
            trial: None,
            #[cfg(debug_assertions)]
            lifecycle: None,
            #[cfg(debug_assertions)]
            privacy: None,
        };
        let target = LaunchTarget {
            config_path: captured.config.to_string_lossy().into_owned(),
            state_dir: captured.state.to_string_lossy().into_owned(),
            source: "bundled".into(),
            candidate_id: build.build_id.clone(),
        };
        write_candidate_exact(
            &paths,
            &build,
            &fs::read(app.join("Contents/MacOS/sluice")).unwrap(),
            true,
        );
        let initial = crate::manager::CoreStatus {
            state: "verified".into(),
            identity: Some(crate::manager::Identity {
                pid: 808,
                started_at: 1_700_000_000_456,
            }),
            build: Some(build.clone()),
        };
        let replacement = crate::manager::CoreStatus {
            state: "verified".into(),
            identity: Some(crate::manager::Identity {
                pid: 809,
                started_at: 1_700_000_000_999,
            }),
            build: Some(build.clone()),
        };
        let calls = Arc::new(Mutex::new(0usize));
        let seen = calls.clone();
        let flow = Arc::new(Mutex::new(Flow {
            revision: 41,
            core: initial.clone(),
            target: Some(target),
            candidate: None,
            receipts: vec![],
            build: build.clone(),
        }));
        let state = flow.clone();
        let fixture = crate::manager::tests_support::Fixture::start(move |request| {
            let mut flow = state.lock().unwrap();
            if request.method == crate::manager::Method::Status {
                let mut count = seen.lock().unwrap();
                *count += 1;
                if *count > 1 {
                    flow.core = replacement.clone();
                }
                return status(request, &flow);
            }
            panic!(
                "replacement must not receive a mutation: {:?}",
                request.method
            );
        });
        let runtime = Runtime::with_client(paths, home.path().to_path_buf(), fixture.client())
            .with_tools(app.join("Contents/MacOS/sluice"), app.clone());
        let core = Arc::new(CoreManager::from_runtime(runtime));
        let store = store_with_core(home.path(), &app, core.clone());
        *calls.lock().unwrap() = 0;
        flow.lock().unwrap().core = initial.clone();
        let expected = Identity {
            pid: 808,
            started_at: 1_700_000_000_456,
        };
        let error = manage_blocking(&store, &core, &captured, &expected, true, true).unwrap_err();
        assert_eq!(error.code, Code::CoreIdentityMismatch);
        assert!(fixture
            .requests()
            .iter()
            .all(|request| request.method == crate::manager::Method::Status));
    }

    #[test]
    fn managed_restart_uses_one_restart_now_not_gui_stop_start() {
        let home = tempfile::tempdir().unwrap();
        let app_root = tempfile::tempdir().unwrap();
        let (app, build) = fixture_app(app_root.path(), "restart");
        let paths = ManagerPaths::for_root(home.path().join("runtime"));
        fs::create_dir_all(&paths.root).unwrap();
        fs::set_permissions(&paths.root, fs::Permissions::from_mode(0o700)).unwrap();
        let captured = CorePaths {
            config: home.path().join("config.toml"),
            state: home.path().join("state"),
            verified: None,
            #[cfg(debug_assertions)]
            trial: None,
            #[cfg(debug_assertions)]
            lifecycle: None,
            #[cfg(debug_assertions)]
            privacy: None,
        };
        let target = LaunchTarget {
            config_path: captured.config.to_string_lossy().into_owned(),
            state_dir: captured.state.to_string_lossy().into_owned(),
            source: "bundled".into(),
            candidate_id: build.build_id.clone(),
        };
        write_candidate_exact(
            &paths,
            &build,
            &fs::read(app.join("Contents/MacOS/sluice")).unwrap(),
            true,
        );
        let flow = Arc::new(Mutex::new(Flow {
            revision: 40,
            core: crate::manager::CoreStatus {
                state: "verified".into(),
                identity: Some(crate::manager::Identity {
                    pid: 808,
                    started_at: 1_700_000_000_456,
                }),
                build: Some(build.clone()),
            },
            target: Some(target),
            candidate: Some(crate::manager::CandidateStatus {
                candidate_id: build.build_id.clone(),
                build: build.clone(),
                source_build_id: "source".into(),
                state: "prepared".into(),
            }),
            receipts: vec![],
            build: build.clone(),
        }));
        let state = flow.clone();
        let fixture = crate::manager::tests_support::Fixture::start(move |request| {
            let mut flow = state.lock().unwrap();
            if request.method == crate::manager::Method::Status {
                return status(request, &flow);
            }
            assert_eq!(
                request.expected_revision.as_ref().unwrap().as_u64(),
                flow.revision
            );
            assert_eq!(request.method, crate::manager::Method::RestartNow);
            flow.revision += 1;
            let id = request.id.clone();
            flow.core = crate::manager::CoreStatus {
                state: "verified".into(),
                identity: Some(crate::manager::Identity {
                    pid: 809,
                    started_at: 1_700_000_000_999,
                }),
                build: Some(flow.build.clone()),
            };
            flow.receipts = vec![crate::manager::CommandReceipt {
                id: id.clone(),
                request_digest: "a".repeat(64),
                accepted_revision: crate::manager::Revision::from_u64(flow.revision),
                state: "completed".into(),
                result_code: String::new(),
            }];
            accepted(request, flow.revision)
        });
        let runtime = Runtime::with_client(paths, home.path().to_path_buf(), fixture.client())
            .with_tools(app.join("Contents/MacOS/sluice"), app.clone());
        let core = Arc::new(CoreManager::from_runtime(runtime));
        let store = store_with_core(home.path(), &app, core.clone());
        let expected = Identity {
            pid: 808,
            started_at: 1_700_000_000_456,
        };
        let outcome = manage_blocking(&store, &core, &captured, &expected, true, true).unwrap();
        match outcome {
            ManageResult::Completed { state } => assert_eq!(state.kind, "running"),
            _ => panic!("unexpected confirmation"),
        }
        let mutations: Vec<_> = fixture
            .requests()
            .into_iter()
            .filter(|request| request.method != crate::manager::Method::Status)
            .map(|request| request.method)
            .collect();
        assert_eq!(mutations, vec![crate::manager::Method::RestartNow]);
    }

    #[test]
    fn accepted_stop_poll_failure_retains_the_accepted_operation_id() {
        let home = tempfile::tempdir().unwrap();
        let app_root = tempfile::tempdir().unwrap();
        let (app, build) = fixture_app(app_root.path(), "stop-poll-failure");
        let paths = ManagerPaths::for_root(home.path().join("runtime"));
        fs::create_dir_all(&paths.root).unwrap();
        fs::set_permissions(&paths.root, fs::Permissions::from_mode(0o700)).unwrap();
        let captured = CorePaths {
            config: home.path().join("config.toml"),
            state: home.path().join("state"),
            verified: None,
            #[cfg(debug_assertions)]
            trial: None,
            #[cfg(debug_assertions)]
            lifecycle: None,
            #[cfg(debug_assertions)]
            privacy: None,
        };
        let target = LaunchTarget {
            config_path: captured.config.to_string_lossy().into_owned(),
            state_dir: captured.state.to_string_lossy().into_owned(),
            source: "bundled".into(),
            candidate_id: build.build_id.clone(),
        };
        write_candidate_exact(
            &paths,
            &build,
            &fs::read(app.join("Contents/MacOS/sluice")).unwrap(),
            true,
        );
        let flow = Arc::new(Mutex::new(Flow {
            revision: 60,
            core: crate::manager::CoreStatus {
                state: "verified".into(),
                identity: Some(crate::manager::Identity {
                    pid: 818,
                    started_at: 1_700_000_000_777,
                }),
                build: Some(build.clone()),
            },
            target: Some(target),
            candidate: None,
            receipts: vec![],
            build: build.clone(),
        }));
        let dead = Arc::new(std::sync::atomic::AtomicBool::new(false));
        let captured_dead = dead.clone();
        let state = flow.clone();
        let fixture = crate::manager::tests_support::Fixture::start(move |request| {
            if captured_dead.load(std::sync::atomic::Ordering::Acquire) {
                panic!("manager exited before the accepted stop could be polled");
            }
            let flow = state.lock().unwrap();
            if request.method == crate::manager::Method::Status {
                return status(request, &flow);
            }
            assert_eq!(request.method, crate::manager::Method::Stop);
            captured_dead.store(true, std::sync::atomic::Ordering::Release);
            accepted(request, flow.revision)
        });
        let runtime = Runtime::with_client(paths, home.path().to_path_buf(), fixture.client())
            .with_tools(app.join("Contents/MacOS/sluice"), app.clone());
        let core = Arc::new(CoreManager::from_runtime(runtime));
        let store = store_with_core(home.path(), &app, core.clone());
        let expected = Identity {
            pid: 818,
            started_at: 1_700_000_000_777,
        };
        let error = manage_blocking(&store, &core, &captured, &expected, false, true).unwrap_err();
        assert!(
            error.request_id.is_some(),
            "accepted stop operation ID survives the poll failure: {error:?}"
        );
    }

    #[test]
    fn restart_uses_the_approved_successor_candidate_without_configuring_while_source_runs() {
        let home = tempfile::tempdir().unwrap();
        let old_app_root = tempfile::tempdir().unwrap();
        let (old_app, old_build) = fixture_app(old_app_root.path(), "restart-old");
        let app_root = tempfile::tempdir().unwrap();
        let (app, build) = fixture_app(app_root.path(), "restart-new");
        let paths = ManagerPaths::for_root(home.path().join("runtime"));
        fs::create_dir_all(&paths.root).unwrap();
        fs::set_permissions(&paths.root, fs::Permissions::from_mode(0o700)).unwrap();
        write_candidate_exact(
            &paths,
            &old_build,
            &fs::read(old_app.join("Contents/MacOS/sluice")).unwrap(),
            true,
        );
        let captured = CorePaths {
            config: home.path().join("config.toml"),
            state: home.path().join("state"),
            verified: None,
            #[cfg(debug_assertions)]
            trial: None,
            #[cfg(debug_assertions)]
            lifecycle: None,
            #[cfg(debug_assertions)]
            privacy: None,
        };
        let target = LaunchTarget {
            config_path: captured.config.to_string_lossy().into_owned(),
            state_dir: captured.state.to_string_lossy().into_owned(),
            source: "bundled".into(),
            candidate_id: old_build.build_id.clone(),
        };
        let flow = Arc::new(Mutex::new(Flow {
            revision: 50,
            core: crate::manager::CoreStatus {
                state: "verified".into(),
                identity: Some(crate::manager::Identity {
                    pid: 808,
                    started_at: 1_700_000_000_456,
                }),
                build: Some(old_build.clone()),
            },
            target: Some(target.clone()),
            candidate: None,
            receipts: vec![],
            build: build.clone(),
        }));
        let state = flow.clone();
        let fixture = crate::manager::tests_support::Fixture::start(move |request| {
            let mut flow = state.lock().unwrap();
            if request.method == crate::manager::Method::Status {
                return status(request, &flow);
            }
            assert_eq!(
                request.expected_revision.as_ref().unwrap().as_u64(),
                flow.revision
            );
            flow.revision += 1;
            let id = request.id.clone();
            match &request.payload {
                crate::manager::Payload::PrepareCandidate { .. } => {
                    flow.candidate = Some(crate::manager::CandidateStatus {
                        candidate_id: flow.build.build_id.clone(),
                        build: flow.build.clone(),
                        source_build_id: "source".into(),
                        state: "prepared".into(),
                    });
                }
                crate::manager::Payload::RestartNow { candidate_id, .. } => {
                    assert_eq!(candidate_id, &flow.build.build_id);
                    assert_eq!(request.expected_core.as_ref().unwrap().pid, 808);
                    flow.core = crate::manager::CoreStatus {
                        state: "verified".into(),
                        identity: Some(crate::manager::Identity {
                            pid: 809,
                            started_at: 1_700_000_000_999,
                        }),
                        build: Some(flow.build.clone()),
                    };
                    let mut next = flow.target.clone().unwrap();
                    next.candidate_id = candidate_id.clone();
                    flow.target = Some(next);
                }
                other => panic!("a running source must not be reconfigured: {other:?}"),
            }
            flow.receipts = vec![crate::manager::CommandReceipt {
                id: id.clone(),
                request_digest: "a".repeat(64),
                accepted_revision: crate::manager::Revision::from_u64(flow.revision),
                state: "completed".into(),
                result_code: String::new(),
            }];
            accepted(request, flow.revision)
        });
        let runtime = Runtime::with_client(paths, home.path().to_path_buf(), fixture.client())
            .with_tools(app.join("Contents/MacOS/sluice"), app.clone());
        let core = Arc::new(CoreManager::from_runtime(runtime));
        let store = store_with_core(home.path(), &app, core.clone());
        let expected = Identity {
            pid: 808,
            started_at: 1_700_000_000_456,
        };
        let outcome = manage_blocking(&store, &core, &captured, &expected, true, true).unwrap();
        match outcome {
            ManageResult::Completed { state } => assert_eq!(state.kind, "running"),
            _ => panic!("unexpected confirmation"),
        }
        let requests = fixture.requests();
        let mutations: Vec<_> = requests
            .iter()
            .filter(|request| request.method != crate::manager::Method::Status)
            .map(|request| request.method)
            .collect();
        assert_eq!(
            mutations,
            vec![
                crate::manager::Method::PrepareCandidate,
                crate::manager::Method::RestartNow
            ],
            "candidate B is published by the restart intent, not configure"
        );
        let restart = requests
            .iter()
            .find(|request| request.method == crate::manager::Method::RestartNow)
            .expect("restart intent");
        assert_eq!(restart.expected_core.as_ref().unwrap().pid, 808);
        match &restart.payload {
            crate::manager::Payload::RestartNow { candidate_id, .. } => {
                assert_eq!(candidate_id, &build.build_id);
            }
            other => panic!("not restart_now: {other:?}"),
        }
    }

    /// A non-terminal C8 stop receipt for the entire polling budget is a
    /// timeout, never a completed stop: the accepted original ID is retained
    /// and no exit can be authorized from it.
    #[test]
    fn task9r3_quit_receipt_timeout_is_not_a_stop() {
        use crate::core::quit_authorization_for_test;
        let fixture = crate::manager::tests_support::Fixture::start(move |request| {
            let mut value =
                crate::manager::tests_support::status_fixture("status-manual-stop.json");
            value.manual_stop = None;
            value.recent_commands.clear();
            let flow = Flow {
                revision: value.revision.as_u64(),
                core: value.core.clone(),
                target: value.launch_target.clone(),
                candidate: value.candidate.clone(),
                receipts: value.recent_commands.clone(),
                build: value.manager_build.clone(),
            };
            match request.method {
                crate::manager::Method::Status => status(request, &flow),
                crate::manager::Method::Stop => accepted(request, flow.revision),
                other => panic!("quit timeout fixture cannot answer {other:?}"),
            }
        });
        let core = Arc::new(CoreManager::with_client(fixture.client()));
        let home = tempfile::tempdir().unwrap();
        let store = SettingsStore::new(home.path().into(), home.path().join("gui"), core.clone());
        let settings = store.get().unwrap();
        store.set(settings).unwrap();
        // The whole production quit flow over the entire (test) budget never
        // sees a terminal receipt: it must time out with the original ID and
        // must not return the Ok that authorizes exit.
        let error = quit_authorization_for_test(&store, &core, Duration::from_millis(250))
            .expect_err("an unfinished stop must never authorize exit");
        assert_eq!(error.code, Code::Timeout);
        let stop = fixture
            .requests()
            .into_iter()
            .find(|request| request.method == crate::manager::Method::Stop)
            .expect("one stop was submitted");
        assert_eq!(
            error.request_id,
            Some(stop.id.clone()),
            "the accepted stop ID is retained on timeout"
        );
        assert!(!fixture
            .requests()
            .iter()
            .any(|request| request.method == crate::manager::Method::ForceStop));
    }

    /// The whole production quit submit must never adopt another operation's
    /// ACK. An ACK naming a different operation, or a success that carries no
    /// accepted operation, is a protocol failure bound to the ID this GUI
    /// submitted: polling a foreign ID could reuse its already-completed stop
    /// receipt and authorize an exit without this Core's own stop proof.
    #[test]
    fn task8_quit_submit_never_adopts_a_foreign_or_missing_ack() {
        use crate::core::quit_authorization_for_test;
        use crate::manager::{CommandReceipt, Method, OperationId, Reply, Revision};

        let foreign = OperationId::parse("90909090909090909090909090909090").unwrap();
        for case in ["foreign_id", "non_ack"] {
            let submitted = Arc::new(Mutex::new(None::<OperationId>));
            let captured = submitted.clone();
            let foreign_id = foreign.clone();
            let fixture = crate::manager::tests_support::Fixture::start(move |request| {
                let live = crate::manager::tests_support::status_fixture("status-manual-stop.json");
                let flow = Flow {
                    revision: live.revision.as_u64(),
                    core: live.core.clone(),
                    target: None,
                    candidate: None,
                    // The foreign operation already has a completed stop
                    // receipt: polling it would look like a valid stop proof.
                    receipts: vec![CommandReceipt {
                        id: foreign_id.clone(),
                        request_digest: "a".repeat(64),
                        accepted_revision: Revision::from_u64(9007199254740994),
                        state: "completed".into(),
                        result_code: "core_stop_requested".into(),
                    }],
                    build: live.manager_build.clone(),
                };
                match request.method {
                    Method::Status => status(request, &flow),
                    Method::Stop => {
                        *captured.lock().unwrap() = Some(request.id.clone());
                        if case == "foreign_id" {
                            Reply::success(
                                request.id.clone(),
                                ReplyResult::Accepted(crate::manager::CommandAccepted {
                                    kind: "accepted".into(),
                                    operation_id: foreign_id.clone(),
                                    accepted_revision: Revision::from_u64(9007199254740994),
                                }),
                            )
                        } else {
                            // A success whose result is not an ACK at all.
                            status(request, &flow)
                        }
                    }
                    other => panic!("quit submit admits only status/stop, got {other:?}"),
                }
            });
            let core = Arc::new(CoreManager::with_client(fixture.client()));
            let home = tempfile::tempdir().unwrap();
            let store =
                SettingsStore::new(home.path().into(), home.path().join("gui"), core.clone());
            let settings = store.get().unwrap();
            store.set(settings).unwrap();

            let error = quit_authorization_for_test(&store, &core, Duration::from_millis(250))
                .expect_err(&format!(
                    "{case}: an unproven stop must never authorize exit"
                ));
            assert_eq!(error.code, Code::Protocol, "{case}");
            let stop_id = submitted
                .lock()
                .unwrap()
                .clone()
                .expect("the quit path submitted one stop");
            assert_eq!(
                error.request_id,
                Some(stop_id),
                "{case}: the submitted operation ID is retained"
            );
            let requests = fixture.requests();
            let stop_index = requests
                .iter()
                .position(|request| request.method == Method::Stop)
                .expect("exactly one stop submission");
            assert_eq!(
                requests
                    .iter()
                    .filter(|request| request.method == Method::Stop)
                    .count(),
                1,
                "{case}: exactly one stop submission"
            );
            assert_eq!(
                stop_index + 1,
                requests.len(),
                "{case}: the rejected ACK must end the quit, never enter a poll"
            );
            assert!(!requests
                .iter()
                .any(|request| request.method == Method::ForceStop));
        }
    }

    fn quit_status_value(
        core: crate::manager::CoreStatus,
        manual_stop: Option<crate::manager::ManualStopStatus>,
    ) -> crate::manager::ManagerStatus {
        let mut value = crate::manager::tests_support::status_fixture("status-manual-stop.json");
        value.revision = crate::manager::Revision::from_u64(51);
        value.launch_target = None;
        value.recent_commands.clear();
        value.manual_stop = manual_stop;
        value.core = core;
        value
    }

    fn quit_absent_status() -> crate::manager::ManagerStatus {
        quit_status_value(
            crate::manager::CoreStatus {
                state: "absent".into(),
                identity: None,
                build: None,
            },
            None,
        )
    }

    /// The no-Core branch checks one observation and then reads a final one.
    /// When that final observation contradicts the checked absence (another
    /// GUI started a Core, an uncertain external instance appeared, or a manual
    /// stop became active), exit must not be authorized: it is busy, with no
    /// stop, force, recovery, resolve or spawn. Only statuses are observed.
    #[test]
    fn task9r3_quit_final_observation_contradiction_is_busy() {
        use crate::core::quit_authorization_for_test;
        use crate::manager::Method;

        for case in ["running", "protected_uncertainty", "manual_stop"] {
            let home = tempfile::tempdir().unwrap();
            let gui = home.path().join("gui");
            let seed = SettingsStore::new(
                home.path().into(),
                gui.clone(),
                Arc::new(CoreManager::new(home.path().join("seed-logs"))),
            );
            let settings = seed.get().unwrap();
            seed.set(settings).unwrap();

            let live = crate::manager::tests_support::status_fixture("status-manual-stop.json");
            let contradiction = match case {
                "running" => quit_status_value(live.core.clone(), None),
                "protected_uncertainty" => quit_status_value(
                    crate::manager::CoreStatus {
                        state: "unverified".into(),
                        identity: Some(crate::manager::Identity {
                            pid: 777,
                            started_at: 1_700_000_000_123,
                        }),
                        build: None,
                    },
                    None,
                ),
                "manual_stop" => {
                    quit_status_value(quit_absent_status().core.clone(), live.manual_stop.clone())
                }
                other => panic!("unknown quit contradiction case {other}"),
            };
            let observed = Arc::new(Mutex::new(0usize));
            let counter = observed.clone();
            let fixture =
                crate::manager::tests_support::Fixture::start(move |request| {
                    match request.method {
                        Method::Status => {
                            let mut count = counter.lock().unwrap();
                            let value = if *count < 2 {
                                quit_absent_status()
                            } else {
                                contradiction.clone()
                            };
                            *count += 1;
                            crate::manager::Reply::success(
                                request.id.clone(),
                                ReplyResult::Status(crate::manager::StatusReply {
                                    kind: "status".into(),
                                    status: value,
                                }),
                            )
                        }
                        other => {
                            panic!("{case}: quit contradiction fixture cannot answer {other:?}")
                        }
                    }
                });

            let marker = home.path().join("recovery-resolve-ran");
            let router = home.path().join("fake-router");
            fs::write(
                &router,
                format!("#!/bin/sh\ntouch '{}'\nexit 1\n", marker.display()),
            )
            .unwrap();
            fs::set_permissions(&router, fs::Permissions::from_mode(0o700)).unwrap();
            let app = home.path().join("app");
            fs::create_dir_all(&app).unwrap();
            let spawned = Arc::new(std::sync::atomic::AtomicUsize::new(0));
            let spawns = spawned.clone();
            let runtime = Runtime::with_client(
                ManagerPaths::for_root(home.path().join("runtime")),
                home.path().to_path_buf(),
                fixture.client(),
            )
            .with_tools(router, app)
            .with_spawner(Arc::new(move |_| {
                spawns.fetch_add(1, std::sync::atomic::Ordering::SeqCst);
                Err(Code::Unsupported.into())
            }));
            let core = Arc::new(CoreManager::from_runtime(runtime));
            let store = SettingsStore::new(home.path().into(), gui, core.clone());

            let error = quit_authorization_for_test(&store, &core, Duration::from_millis(250))
                .expect_err("a contradictory final observation must never authorize exit");
            assert_eq!(error.code, Code::TransactionBusy, "{case}: busy");
            assert!(
                error.current_status.is_some(),
                "{case}: the contradictory status is reported"
            );
            let requests = fixture.requests();
            assert!(
                requests
                    .iter()
                    .all(|request| request.method == Method::Status),
                "{case}: contradiction sends no stop/force/recovery mutation"
            );
            assert_eq!(
                *observed.lock().unwrap(),
                3,
                "{case}: one capture, one checked absence and one final observation"
            );
            assert_eq!(
                spawned.load(std::sync::atomic::Ordering::SeqCst),
                0,
                "{case}: no manager spawn"
            );
            assert!(!marker.exists(), "{case}: no recovery resolve");
        }
    }

    /// Quit preparation must observe authority only: an unavailable manager may
    /// not turn the settings/paths read into a recovery resolve or spawn just
    /// because the GUI is exiting.
    #[test]
    fn task9r3_quit_preparation_never_recovers_authority() {
        use crate::core::quit_authorization_for_test;
        let home = tempfile::tempdir().unwrap();
        let gui = home.path().join("gui");
        let setup = SettingsStore::new(
            home.path().into(),
            gui.clone(),
            Arc::new(CoreManager::new(home.path().join("logs"))),
        );
        let settings = setup.get().unwrap();
        setup.set(settings).unwrap();

        let marker = home.path().join("recovery-resolve-ran");
        let router = home.path().join("fake-router");
        fs::write(
            &router,
            format!("#!/bin/sh\ntouch '{}'\nexit 1\n", marker.display()),
        )
        .unwrap();
        fs::set_permissions(&router, fs::Permissions::from_mode(0o700)).unwrap();
        let app = home.path().join("app");
        fs::create_dir_all(&app).unwrap();
        let spawned = Arc::new(std::sync::atomic::AtomicUsize::new(0));
        let counter = spawned.clone();
        let runtime = Runtime::with_client(
            ManagerPaths::for_root(home.path().join("runtime")),
            home.path().to_path_buf(),
            crate::manager::ManagerClient::new(home.path().join("runtime/manager.sock")),
        )
        .with_tools(router, app)
        .with_spawner(Arc::new(move |_| {
            counter.fetch_add(1, std::sync::atomic::Ordering::SeqCst);
            Err(ManagerError::new(Code::Unsupported))
        }));
        let core = Arc::new(CoreManager::from_runtime(runtime));
        let store = SettingsStore::new(home.path().into(), gui, core.clone());
        // The production quit preparation with no reachable manager observes
        // authority only: it must fail closed without resolving or spawning.
        let error = quit_authorization_for_test(&store, &core, Duration::from_millis(250))
            .expect_err("unavailable authority must never authorize exit");
        assert_eq!(error.code, Code::ConnectFailed);
        assert!(
            !marker.exists(),
            "quit preparation resolved a recovery selection"
        );
        assert_eq!(
            spawned.load(std::sync::atomic::Ordering::SeqCst),
            0,
            "quit preparation spawned a manager"
        );
    }

    /// A post-acceptance failure in this GUI's own cleanup/state write must
    /// still name the accepted manager operation, never a fresh request.
    fn accepted_cleanup_case(restart: bool) {
        use crate::manager::{CoreStatus, OperationId, Reply, Request};

        let home = tempfile::tempdir().unwrap();
        let app_root = tempfile::tempdir().unwrap();
        let (app, build) = fixture_app(app_root.path(), "accepted-cleanup");
        let paths = ManagerPaths::for_root(home.path().join("runtime"));
        fs::create_dir_all(&paths.root).unwrap();
        fs::set_permissions(&paths.root, fs::Permissions::from_mode(0o700)).unwrap();
        write_candidate_exact(
            &paths,
            &build,
            &fs::read(app.join("Contents/MacOS/sluice")).unwrap(),
            true,
        );
        let captured = CorePaths {
            config: home.path().join("config.toml"),
            state: home.path().join("state"),
            verified: None,
            #[cfg(debug_assertions)]
            trial: None,
            #[cfg(debug_assertions)]
            lifecycle: None,
            #[cfg(debug_assertions)]
            privacy: None,
        };
        let target = LaunchTarget {
            config_path: captured.config.to_string_lossy().into_owned(),
            state_dir: captured.state.to_string_lossy().into_owned(),
            source: "bundled".into(),
            candidate_id: build.build_id.clone(),
        };
        let flow = Arc::new(Mutex::new(Flow {
            revision: 40,
            core: CoreStatus {
                state: "verified".into(),
                identity: Some(crate::manager::Identity {
                    pid: 808,
                    started_at: 1_700_000_000_456,
                }),
                build: Some(build.clone()),
            },
            target: Some(target),
            candidate: Some(crate::manager::CandidateStatus {
                candidate_id: build.build_id.clone(),
                build: build.clone(),
                source_build_id: "source".into(),
                state: "prepared".into(),
            }),
            receipts: vec![],
            build: build.clone(),
        }));
        let (entered_tx, entered_rx) = std::sync::mpsc::channel::<OperationId>();
        let (go_tx, go_rx) = std::sync::mpsc::channel::<()>();
        let go_rx = Arc::new(Mutex::new(go_rx));
        let state = flow.clone();
        let handler = move |request: &Request| -> Reply {
            if request.method == crate::manager::Method::Status {
                return status(request, &state.lock().unwrap());
            }
            let id = request.id.clone();
            entered_tx.send(id).unwrap();
            go_rx
                .lock()
                .unwrap()
                .recv_timeout(Duration::from_secs(5))
                .unwrap();
            let mut flow = state.lock().unwrap();
            if restart {
                assert_eq!(request.method, crate::manager::Method::RestartNow);
                assert_eq!(request.expected_revision.as_ref().unwrap().as_u64(), 40);
                flow.revision = 41;
                flow.core = CoreStatus {
                    state: "verified".into(),
                    identity: Some(crate::manager::Identity {
                        pid: 809,
                        started_at: 1_700_000_000_999,
                    }),
                    build: Some(flow.build.clone()),
                };
                flow.receipts = vec![crate::manager::CommandReceipt {
                    id: request.id.clone(),
                    request_digest: "a".repeat(64),
                    accepted_revision: crate::manager::Revision::from_u64(41),
                    state: "completed".into(),
                    result_code: String::new(),
                }];
                accepted(request, 41)
            } else {
                assert_eq!(request.method, crate::manager::Method::Stop);
                assert_eq!(request.expected_revision.as_ref().unwrap().as_u64(), 40);
                flow.revision = 43;
                flow.core = CoreStatus {
                    state: "absent".into(),
                    identity: None,
                    build: None,
                };
                flow.receipts.clear();
                accepted(request, 43)
            }
        };
        let fixture = crate::manager::tests_support::Fixture::start(handler);
        let runtime = Runtime::with_client(paths, home.path().to_path_buf(), fixture.client())
            .with_tools(app.join("Contents/MacOS/sluice"), app.clone());
        let core = Arc::new(CoreManager::from_runtime(runtime));
        let store = store_with_core(home.path(), &app, core.clone());
        let expected = Identity {
            pid: 808,
            started_at: 1_700_000_000_456,
        };
        let (accepted_id, result) = std::thread::scope(|scope| {
            let handle =
                scope.spawn(|| manage_blocking(&store, &core, &captured, &expected, restart, true));
            let accepted_id = entered_rx
                .recv_timeout(Duration::from_secs(5))
                .expect("manager accepted the mutation");
            let settings = home.path().join("gui/gui-settings.json");
            fs::set_permissions(&settings, fs::Permissions::from_mode(0o000)).unwrap();
            go_tx.send(()).unwrap();
            let result = handle.join().unwrap();
            let _ = fs::set_permissions(&settings, fs::Permissions::from_mode(0o600));
            (accepted_id, result)
        });
        let error = result.unwrap_err();
        assert_eq!(
            error.request_id,
            Some(accepted_id.clone()),
            "restart={restart}: cleanup failure must report the accepted operation"
        );
        assert_eq!(
            fixture
                .requests()
                .iter()
                .filter(|request| request.method != crate::manager::Method::Status)
                .count(),
            1,
            "restart={restart}: the accepted mutation is never replayed"
        );
    }

    #[test]
    fn task9r3_accepted_id_cleanup() {
        accepted_cleanup_case(true);
        accepted_cleanup_case(false);
    }

    /// Once a terminal successful status is observed, a later state query must
    /// not turn that success into an error. The terminal status is authoritative.
    fn accepted_state_error_case(restart: bool) {
        use crate::manager::{
            CommandReceipt, CoreStatus, Method, OperationId, Reply, ReplyError, Revision,
        };
        use std::sync::atomic::{AtomicUsize, Ordering};

        let home = tempfile::tempdir().unwrap();
        let app_root = tempfile::tempdir().unwrap();
        let (app, build) = fixture_app(app_root.path(), "accepted-state-error");
        let paths = ManagerPaths::for_root(home.path().join("runtime"));
        fs::create_dir_all(&paths.root).unwrap();
        fs::set_permissions(&paths.root, fs::Permissions::from_mode(0o700)).unwrap();
        write_candidate_exact(
            &paths,
            &build,
            &fs::read(app.join("Contents/MacOS/sluice")).unwrap(),
            true,
        );
        let captured = CorePaths {
            config: home.path().join("config.toml"),
            state: home.path().join("state"),
            verified: None,
            #[cfg(debug_assertions)]
            trial: None,
            #[cfg(debug_assertions)]
            lifecycle: None,
            #[cfg(debug_assertions)]
            privacy: None,
        };
        let target = LaunchTarget {
            config_path: captured.config.to_string_lossy().into_owned(),
            state_dir: captured.state.to_string_lossy().into_owned(),
            source: "bundled".into(),
            candidate_id: build.build_id.clone(),
        };
        let flow = Arc::new(Mutex::new(Flow {
            revision: 40,
            core: CoreStatus {
                state: "verified".into(),
                identity: Some(crate::manager::Identity {
                    pid: 808,
                    started_at: 1_700_000_000_456,
                }),
                build: Some(build.clone()),
            },
            target: Some(target),
            candidate: Some(crate::manager::CandidateStatus {
                candidate_id: build.build_id.clone(),
                build: build.clone(),
                source_build_id: "source".into(),
                state: "prepared".into(),
            }),
            receipts: vec![],
            build: build.clone(),
        }));
        let accepted_id = Arc::new(Mutex::new(None::<OperationId>));
        let post_ack_status = Arc::new(AtomicUsize::new(0));
        let state = flow.clone();
        let captured_accepted = accepted_id.clone();
        let captured_posts = post_ack_status.clone();
        let fixture = crate::manager::tests_support::Fixture::start(move |request| {
            if request.method == Method::Status {
                if captured_accepted.lock().unwrap().is_none() {
                    return status(request, &state.lock().unwrap());
                }
                let poll = captured_posts.fetch_add(1, Ordering::SeqCst) + 1;
                if poll == 1 {
                    return status(request, &state.lock().unwrap());
                }
                // The extraneous status query after a known terminal status is
                // unavailable; the earlier terminal status must still win.
                return Reply::failure(
                    request.id.clone(),
                    ReplyError {
                        code: "io".into(),
                        current_status: None,
                    },
                );
            }
            let mut flow = state.lock().unwrap();
            if restart {
                assert_eq!(request.method, Method::RestartNow);
                assert_eq!(request.expected_revision.as_ref().unwrap().as_u64(), 40);
                flow.revision = 41;
                flow.core = CoreStatus {
                    state: "verified".into(),
                    identity: Some(crate::manager::Identity {
                        pid: 809,
                        started_at: 1_700_000_000_999,
                    }),
                    build: Some(flow.build.clone()),
                };
                flow.receipts = vec![CommandReceipt {
                    id: request.id.clone(),
                    request_digest: "a".repeat(64),
                    accepted_revision: Revision::from_u64(41),
                    state: "completed".into(),
                    result_code: String::new(),
                }];
                *captured_accepted.lock().unwrap() = Some(request.id.clone());
                accepted(request, 41)
            } else {
                assert_eq!(request.method, Method::Stop);
                assert_eq!(request.expected_revision.as_ref().unwrap().as_u64(), 40);
                flow.revision = 43;
                flow.core = CoreStatus {
                    state: "absent".into(),
                    identity: None,
                    build: None,
                };
                flow.receipts.clear();
                *captured_accepted.lock().unwrap() = Some(request.id.clone());
                accepted(request, 43)
            }
        });
        let runtime = Runtime::with_client(paths, home.path().to_path_buf(), fixture.client())
            .with_tools(app.join("Contents/MacOS/sluice"), app.clone());
        let core = Arc::new(CoreManager::from_runtime(runtime));
        let store = store_with_core(home.path(), &app, core.clone());
        let expected = Identity {
            pid: 808,
            started_at: 1_700_000_000_456,
        };
        let outcome = manage_blocking(&store, &core, &captured, &expected, restart, true)
            .expect("the terminal status must be authoritative");
        match outcome {
            ManageResult::Completed { state } => {
                assert_eq!(state.kind, if restart { "running" } else { "none" })
            }
            other => panic!("restart={restart}: unexpected outcome {other:?}"),
        }
        assert_eq!(
            post_ack_status.load(Ordering::SeqCst),
            1,
            "restart={restart}: no extraneous state query after terminal success"
        );
    }

    #[test]
    fn task9r3_accepted_id_state_error() {
        accepted_state_error_case(true);
        accepted_state_error_case(false);
    }
}
