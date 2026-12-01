//! DEBUG-only pre-Tauri Native entry for the managed-switch Tart acceptance.
//!
//! Compiled only in debug builds. Selected by `GUI_MANAGED_PROBE=tart` and run
//! before Tauri creates any AppKit/WebView state, so it cannot open a window or
//! touch a user session. It refuses to run unless HOME, the app config dir, the
//! OpenCode config dir, TMPDIR and the input/output files all live under a
//! private 0700 root carrying the harness nonce, and unless
//! `ROUTER_TEST_INSTANCE=1`.
//!
//! It calls the same native functions the GUI commands use (`pair_at`,
//! `preview_at`, `write_prepared`, `list_accounts_at`, `identify_accounts_at`,
//! `select_scope_at`, `get_scope_at`, `status_at`). It does not change the
//! managed config patch logic. Results contain only safe projections: scope
//! ids, revisions, opaque connection refs, labels/methods/statuses and
//! SHA-256 digests. Capability files, control/data tokens, OAuth tokens and raw
//! request bodies never leave the private files or the process.

use crate::error::Code;
use crate::manager::ManagerError;
use crate::settings::{CoreOwnership, RouterSource, Settings, SettingsStore};
use serde::Deserialize;
use serde_json::{json, Value};
use std::{
    ffi::{CStr, OsStr},
    fs::{self, OpenOptions},
    io::{Read, Write},
    net::{SocketAddr, SocketAddrV4, TcpStream},
    os::unix::{
        ffi::OsStrExt,
        fs::{MetadataExt, OpenOptionsExt, PermissionsExt},
    },
    path::{Path, PathBuf},
    sync::Arc,
    time::{Duration, Instant, SystemTime, UNIX_EPOCH},
};

const ENV_ENABLED: &str = "GUI_MANAGED_PROBE";
const ENV_ROOT: &str = "GUI_MANAGED_PROBE_ROOT";
const ENV_NONCE: &str = "GUI_MANAGED_PROBE_NONCE";
const ENV_ACTION: &str = "GUI_MANAGED_PROBE_ACTION";
const ENV_OUT: &str = "GUI_MANAGED_PROBE_OUT";
const ENV_INSTANCE: &str = "GUI_MANAGED_PROBE_INSTANCE";
const ENV_LOCATION: &str = "GUI_MANAGED_PROBE_LOCATION";
const ENV_SCOPE: &str = "GUI_MANAGED_PROBE_SCOPE";
const ENV_TARGET: &str = "GUI_MANAGED_PROBE_TARGET";
const ENV_CORE_RUNTIME: &str = "GUI_MANAGED_PROBE_CORE_RUNTIME";
const ENV_ROUTER_SHA: &str = "GUI_MANAGED_PROBE_ROUTER_SHA256";
const ENV_CONFIG_DIR: &str = "MODELROUTER_OPENCODE_CONFIG_DIR";
const ENV_RESOURCE_DIR: &str = "MODELROUTER_MANAGED_RESOURCE_DIR";
const FIXED_IDENTIFIER: &str = "local.modelrouter.gui.c3-runtime";
const MAX_JSON: usize = 256 * 1024;
const MAX_START_AGE_MS: i64 = 180_000;
const ACTIONS: [&str; 4] = ["prepare", "accounts", "select", "status"];

/// No-manager ownership adapter: the probe talks directly to the Core control
/// API from explicit config/state paths and never starts a manager.
struct ProbeOwnership;

impl CoreOwnership for ProbeOwnership {
    fn with_running(
        &self,
        update: &mut dyn FnMut(bool) -> Result<(), ManagerError>,
    ) -> Result<(), ManagerError> {
        update(false)
    }
}

/// Returns Some(exit_code) when the probe entry is selected.
pub(crate) fn entry() -> Option<i32> {
    std::env::var_os(ENV_ENABLED)?;
    let code = match run() {
        Ok(()) => 0,
        Err(reason) => {
            // Only a fixed, non-secret reason crosses stderr.
            eprintln!("managed_probe_error={reason}");
            2
        }
    };
    Some(code)
}

fn run() -> Result<(), String> {
    if std::env::var(ENV_ENABLED).as_deref() != Ok("tart") {
        return Err("probe_mode_invalid".into());
    }
    let action = std::env::var(ENV_ACTION).map_err(|_| "action_missing".to_string())?;
    if !ACTIONS.contains(&action.as_str()) {
        return Err("action_invalid".into());
    }
    let root = private_root()?;
    let out = private_output(&root)?;
    let (ctx, core) = Context::new(root)?;
    let result = tauri::async_runtime::block_on(FIXTURE_CORE.scope(core, execute(&ctx, &action)));
    let saved = match &result {
        Ok(value) => json!({"ok": true, "action": action, "result": value}),
        Err(error) => json!({"ok": false, "action": action, "error": error}),
    };
    write_private_json(&out, &saved)?;
    result.map(|_| ()).map_err(|error| error.to_string())
}

struct Context {
    root: PathBuf,
    store: SettingsStore,
    plans: crate::opencode::Plans,
}

tokio::task_local! {
    pub(super) static FIXTURE_CORE: FixtureCore;
}

pub(super) struct FixtureCore {
    receipt: CoreReceipt,
    birth: (u64, u64),
    control: ListenerPin,
    data: ListenerPin,
    authorization: reqwest::header::HeaderValue,
    dirs: Vec<Pin>,
    files: Vec<FilePin>,
    router: Pin,
    runtime: PathBuf,
    host: Option<(u32, (u64, u64), PathBuf)>,
}

#[derive(Clone, Deserialize)]
#[serde(deny_unknown_fields)]
struct CoreReceipt {
    pid: u32,
    started_at: i64,
    version: String,
    commit: String,
    control_addr: String,
    data_addr: String,
    state_dir: PathBuf,
    #[serde(rename = "test")]
    test: bool,
}

impl Context {
    fn new(root: PathBuf) -> Result<(Self, FixtureCore), String> {
        let home = PathBuf::from(std::env::var_os("HOME").ok_or("home_missing")?);
        let config_dir = home
            .join("Library/Application Support")
            .join(FIXED_IDENTIFIER);
        let opencode =
            PathBuf::from(std::env::var_os(ENV_CONFIG_DIR).ok_or("opencode_dir_missing")?);
        let tmp = PathBuf::from(std::env::var_os("TMPDIR").ok_or("tmp_missing")?);
        if home != root.join("home")
            || config_dir
                != root
                    .join("home/Library/Application Support")
                    .join(FIXED_IDENTIFIER)
            || opencode != root.join("opencode-config")
            || tmp != root.join("tmp")
        {
            return Err("paths_outside_probe_root".into());
        }
        if std::env::var("ROUTER_TEST_INSTANCE").as_deref() != Ok("1") {
            return Err("router_test_instance_missing".into());
        }
        for key in [
            "GUI_G0_PROBE",
            "GUI_G1_PROBE",
            "GUI_G2_PROBE",
            "GUI_C3_PROBE",
            "GUI_C4_ACCEPTANCE",
            "GUI_C4_TRIAL_ROOT",
            "GUI_LIFECYCLE_ROOT",
            "GUI_LIFECYCLE_INSTANCE",
            "MODELROUTER_AUTOSTART_TEST",
        ] {
            if std::env::var_os(key).is_some() {
                return Err("another_probe_is_active".into());
            }
        }
        let dirs = [
            root.clone(),
            home.clone(),
            config_dir.clone(),
            opencode,
            tmp,
            root.join("state"),
            root.join("project"),
            root.join("resource"),
            root.join("bin"),
            root.join("core"),
            root.join("core/state"),
            root.join("core/runtime"),
        ]
        .into_iter()
        .map(|dir| Pin::capture(&dir, true))
        .collect::<Result<Vec<_>, _>>()?;
        let resource =
            PathBuf::from(std::env::var_os(ENV_RESOURCE_DIR).ok_or("resource_dir_missing")?);
        if resource != root.join("resource") {
            return Err("resource_dir_invalid".into());
        }
        let mut files = Vec::new();
        for entry in fs::read_dir(&resource).map_err(|_| "resource_dir_invalid")? {
            let path = entry.map_err(|_| "resource_dir_invalid")?.path();
            files.push(FilePin::read(&path)?.0);
        }
        let settings_path = config_dir.join("gui-settings.json");
        files.push(FilePin::read(&settings_path)?.0);
        let store = SettingsStore::new(home, config_dir, Arc::new(ProbeOwnership));
        let settings = store.get().map_err(code_string)?;
        guard_settings(&settings, &root)?;
        let (config, state, runtime) = guard_fixture_paths(&root)?;
        let runtime_env =
            PathBuf::from(std::env::var_os(ENV_CORE_RUNTIME).ok_or("core_runtime_missing")?);
        if runtime_env != runtime {
            return Err("core_runtime_env_mismatch".into());
        }
        let router_path = root.join("bin/router");
        let router = Pin::capture(&router_path, false)?;
        let expected_sha = std::env::var(ENV_ROUTER_SHA).map_err(|_| "router_sha_missing")?;
        guard_router_digest(&router_path, &expected_sha)?;
        let (config_pin, config_bytes) = FilePin::read(&config)?;
        files.push(config_pin);
        let config: toml::Value =
            toml::from_str(std::str::from_utf8(&config_bytes).map_err(|_| "core_config_invalid")?)
                .map_err(|_| "core_config_invalid")?;
        let server = config.get("server").ok_or("core_config_invalid")?;
        let addr = |name| {
            server
                .get(name)
                .and_then(toml::Value::as_str)
                .ok_or("core_config_invalid")
        };
        let control_addr = addr("control_addr")?;
        let (receipt_pin, raw) = FilePin::read(&runtime.join("test-instance.json"))?;
        files.push(receipt_pin);
        if !crate::manager::no_duplicate_keys(&raw) {
            return Err("core_receipt_duplicate_key".into());
        }
        let receipt: CoreReceipt =
            serde_json::from_slice(&raw).map_err(|_| "core_receipt_invalid")?;
        if receipt.pid != env_pid("GUI_MANAGED_PROBE_CORE_PID")?
            || std::env::var("GUI_MANAGED_PROBE_CORE_ADDR").as_deref() != Ok(control_addr)
            || receipt.data_addr != addr("data_addr")?
        {
            return Err("core_receipt_launch_mismatch".into());
        }
        verify_core_receipt(&receipt, &router_path, &state, control_addr, &runtime)?;
        let (token_pin, token) = FilePin::read(&state.join("control-token"))?;
        if std::env::var("GUI_MANAGED_PROBE_TOKEN_SHA256").as_deref() != Ok(&token_pin.digest) {
            return Err("core_token_snapshot_mismatch".into());
        }
        files.push(token_pin);
        files.push(FilePin::read(&runtime.join("core-instance.lock"))?.0);
        files.push(FilePin::read(&state.join("router.json"))?.0);
        let authorization = crate::paths::parse_token(token)
            .and_then(|token| token.authorization())
            .map_err(code_string)?;
        let host = if std::env::var_os("GUI_MANAGED_PROBE_HOST_PID").is_some() {
            let host = PathBuf::from(
                std::env::var_os("GUI_MANAGED_PROBE_HOST_EXE").ok_or("host_exe_missing")?,
            );
            let pid = env_pid("GUI_MANAGED_PROBE_HOST_PID")?;
            if !host.starts_with(root.join("official"))
                || !clean_absolute(&host)
                || fs::canonicalize(&host).ok().as_ref() != Some(&host)
                || process_path(pid)? != host
            {
                return Err("bridge_not_bound_to_fixture".into());
            }
            Some((
                pid,
                super::process_start_identity(pid).map_err(code_string)?,
                host,
            ))
        } else {
            None
        };
        let core = FixtureCore {
            birth: super::process_start_identity(receipt.pid).map_err(code_string)?,
            control: ListenerPin::new(receipt.pid, parse_addr(control_addr)?)?,
            data: ListenerPin::new(receipt.pid, parse_addr(&receipt.data_addr)?)?,
            receipt,
            authorization,
            dirs,
            files,
            router,
            runtime,
            host,
        };
        core.verify()?;
        Ok((
            Self {
                root,
                store,
                plans: Default::default(),
            },
            core,
        ))
    }

    fn scope(&self, scope_id: &str) -> Result<super::ManagedPaths, String> {
        if scope_id.len() != 32
            || !scope_id
                .bytes()
                .all(|b| b.is_ascii_hexdigit() && !b.is_ascii_uppercase())
        {
            return Err("scope_id_invalid".into());
        }
        Ok(super::ManagedPaths::from_store(&self.store))
    }

    fn resource(&self) -> Result<super::ResourceBundle, String> {
        super::resource_bundle_at(&self.root.join("resource")).map_err(code_string)
    }

    fn binding(&self, paths: &super::ScopePaths) -> Result<super::ManagedBinding, String> {
        let binding = super::read_binding(paths).map_err(code_string)?;
        let cap = read_private_json(&paths.capability)?;
        let addr = FIXTURE_CORE
            .with(FixtureCore::control_addr)
            .map_err(code_string)?;
        if binding.location
            != self
                .root
                .join("project")
                .to_str()
                .ok_or("location_invalid")?
            || binding.instance_id != "opencode-tart-242"
            || cap["core_url"] != format!("http://{addr}")
        {
            return Err("scope_not_bound_to_fixture".into());
        }
        Ok(binding)
    }
}

impl FixtureCore {
    fn verify(&self) -> Result<(), String> {
        for dir in &self.dirs {
            dir.verify()?;
        }
        self.router.verify()?;
        for file in &self.files {
            file.verify()?;
        }
        self.verify_peer()?;
        if !crate::services::lock_held(&self.runtime.join("core-instance.lock"))
            .map_err(code_string)?
        {
            return Err("core_lock_not_held".into());
        }
        Ok(())
    }

    fn verify_peer(&self) -> Result<(), String> {
        let pid = self.receipt.pid;
        if super::process_start_identity(pid).map_err(code_string)? != self.birth
            || process_path(pid)? != self.router.path
        {
            return Err("core_process_replaced".into());
        }
        self.control.verify(pid)?;
        self.data.verify(pid)
    }

    pub(super) fn control_addr(&self) -> Result<String, Code> {
        self.verify().map_err(|_| Code::OpencodeConflict)?;
        Ok(self.control.addr.to_string())
    }

    pub(super) fn verify_bridge(&self, pid: u32) -> Result<(), Code> {
        self.verify().map_err(|_| Code::OpencodeConflict)?;
        let (expected, birth, host) = self.host.as_ref().ok_or(Code::OpencodeConflict)?;
        if pid != *expected
            || super::process_start_identity(pid)? != *birth
            || process_path(pid).map_err(|_| Code::OpencodeConflict)? != *host
        {
            return Err(Code::OpencodeConflict);
        }
        Ok(())
    }

    // HTTP/1.0 + close means no pooling, redirects, retries or chunked bodies.
    // Verify the accepted end of this exact connection before writing auth.
    pub(super) fn exchange(
        &self,
        method: &reqwest::Method,
        path: &str,
        body: Option<&[u8]>,
    ) -> Result<(reqwest::StatusCode, Vec<u8>), Code> {
        self.verify().map_err(|_| Code::OpencodeConflict)?;
        let timeout = Duration::from_secs(5);
        let mut stream = TcpStream::connect_timeout(&self.control.addr.into(), timeout)
            .map_err(|_| Code::ConnectFailed)?;
        stream
            .set_read_timeout(Some(timeout))
            .map_err(|_| Code::Io)?;
        stream
            .set_write_timeout(Some(timeout))
            .map_err(|_| Code::Io)?;
        let peer = v4(stream.local_addr().map_err(|_| Code::ConnectFailed)?)
            .map_err(|_| Code::ConnectFailed)?;
        let deadline = Instant::now() + Duration::from_secs(1);
        loop {
            self.verify_peer().map_err(|_| Code::OpencodeConflict)?;
            if core_socket(self.receipt.pid, self.control.addr, Some(peer))
                .map_err(|_| Code::OpencodeConflict)?
                .is_some()
            {
                break;
            }
            if Instant::now() >= deadline {
                return Err(Code::OpencodeConflict);
            }
            std::thread::sleep(Duration::from_millis(5));
        }
        self.verify().map_err(|_| Code::OpencodeConflict)?;
        let body = body.unwrap_or_default();
        write!(stream, "{method} {path} HTTP/1.0\r\nHost: {}\r\nAccept: application/json\r\nContent-Type: application/json\r\nContent-Length: {}\r\nConnection: close\r\nAuthorization: ", self.control.addr, body.len())
            .and_then(|()| stream.write_all(self.authorization.as_bytes()))
            .and_then(|()| stream.write_all(b"\r\n\r\n"))
            .and_then(|()| stream.write_all(body))
            .map_err(|_| Code::ConnectFailed)?;
        let mut raw = Vec::new();
        let max = 2 * 1024 * 1024;
        stream
            .take((max + 8192 + 1) as u64)
            .read_to_end(&mut raw)
            .map_err(|_| Code::Io)?;
        let end = raw
            .windows(4)
            .position(|part| part == b"\r\n\r\n")
            .filter(|end| *end <= 8192)
            .ok_or(Code::Protocol)?;
        let headers = std::str::from_utf8(&raw[..end]).map_err(|_| Code::Protocol)?;
        let status = headers.split_whitespace().nth(1).ok_or(Code::Protocol)?;
        if !headers.starts_with("HTTP/1.0 ")
            || headers
                .lines()
                .skip(1)
                .any(|line| line.to_ascii_lowercase().starts_with("transfer-encoding:"))
        {
            return Err(Code::Protocol);
        }
        let status =
            reqwest::StatusCode::from_bytes(status.as_bytes()).map_err(|_| Code::Protocol)?;
        if raw.len() - end - 4 > max {
            return Err(Code::TooLarge);
        }
        Ok((status, raw.split_off(end + 4)))
    }
}

struct ListenerPin {
    addr: SocketAddrV4,
    identity: (i32, u64),
}

impl ListenerPin {
    fn new(pid: u32, addr: SocketAddrV4) -> Result<Self, String> {
        let identity = core_socket(pid, addr, None)?.ok_or("core_listener_missing")?;
        Ok(Self { addr, identity })
    }

    fn verify(&self, pid: u32) -> Result<(), String> {
        if core_socket(pid, self.addr, None)? != Some(self.identity) {
            return Err("core_listener_replaced".into());
        }
        Ok(())
    }
}

fn v4(addr: SocketAddr) -> Result<SocketAddrV4, String> {
    match addr {
        SocketAddr::V4(addr) if addr.ip().octets() == [127, 0, 0, 1] => Ok(addr),
        _ => Err("core_address_invalid".into()),
    }
}

fn parse_addr(addr: &str) -> Result<SocketAddrV4, String> {
    let socket = v4(addr.parse().map_err(|_| "core_address_invalid")?)?;
    if socket.port() < 1024 || socket.to_string() != addr {
        return Err("core_address_invalid".into());
    }
    Ok(socket)
}

#[cfg(target_os = "macos")]
fn core_socket(
    pid: u32,
    local: SocketAddrV4,
    peer: Option<SocketAddrV4>,
) -> Result<Option<(i32, u64)>, String> {
    let mut fds: [libc::proc_fdinfo; 1024] = unsafe { std::mem::zeroed() };
    let bytes = unsafe {
        libc::proc_pidinfo(
            pid as i32,
            libc::PROC_PIDLISTFDS,
            0,
            fds.as_mut_ptr().cast(),
            std::mem::size_of_val(&fds) as i32,
        )
    };
    if bytes <= 0 || bytes as usize >= std::mem::size_of_val(&fds) {
        return Err("core_fds_unavailable".into());
    }
    let mut identity = None;
    for fd in &fds[..bytes as usize / std::mem::size_of::<libc::proc_fdinfo>()] {
        if fd.proc_fdtype != 2 {
            // PROX_FDTYPE_SOCKET
            continue;
        }
        // Darwin sys/proc_info.h: socket_fdinfo and the IPv4 fields of tcp_sockinfo.
        let mut raw = [0u8; 792];
        if unsafe { libc::proc_pidfdinfo(pid as i32, fd.proc_fd, 3, raw.as_mut_ptr().cast(), 792) }
            != 792
        {
            continue;
        }
        let int = |offset| i32::from_ne_bytes(raw[offset..offset + 4].try_into().unwrap());
        let port = |offset| u16::from_be_bytes([raw[offset], raw[offset + 1]]);
        if int(184) != libc::AF_INET
            || int(256) != 2
            || port(268) != local.port()
            || raw[324..328] != local.ip().octets()
        {
            continue;
        }
        let matches = match peer {
            None => int(344) == 1, // TSI_S_LISTEN
            Some(peer) => {
                int(344) == 4 && port(264) == peer.port() && raw[308..312] == peer.ip().octets()
            }
        };
        if matches {
            let generation = u64::from_ne_bytes(raw[272..280].try_into().unwrap());
            if generation == 0 || identity.replace((fd.proc_fd, generation)).is_some() {
                return Err("core_socket_identity_ambiguous".into());
            }
        }
    }
    Ok(identity)
}

#[cfg(not(target_os = "macos"))]
fn core_socket(
    _: u32,
    _: SocketAddrV4,
    _: Option<SocketAddrV4>,
) -> Result<Option<(i32, u64)>, String> {
    Err("core_identity_unsupported".into())
}

fn env_pid(key: &str) -> Result<u32, String> {
    std::env::var(key)
        .ok()
        .and_then(|value| value.parse::<u32>().ok())
        .filter(|pid| (2..=i32::MAX as u32).contains(pid))
        .ok_or_else(|| "fixture_pid_invalid".into())
}

fn verify_fixture() -> Result<(), String> {
    FIXTURE_CORE.with(FixtureCore::verify)
}

async fn execute(ctx: &Context, action: &str) -> Result<Value, String> {
    verify_fixture()?;
    match action {
        "prepare" => prepare(ctx).await,
        "accounts" => accounts(ctx).await,
        "select" => select(ctx).await,
        "status" => status(ctx).await,
        _ => Err("action_invalid".into()),
    }
}

async fn prepare(ctx: &Context) -> Result<Value, String> {
    let path = crate::opencode::default_target_path(&ctx.store).map_err(code_string)?;
    if path != ctx.root.join("opencode-config/opencode.json") {
        return Err("config_outside_fixture".into());
    }
    let target_pin = FilePin::read(&path)?.0;
    let target = {
        let mut plan = ctx.plans.0.lock().map_err(|_| "plans_lock".to_string())?;
        plan.select(Some(path.clone()), true, false)
            .map_err(code_string)?;
        if !plan.session_read_allowed() {
            return Err("target_not_selected".into());
        }
        plan.target_for_display(&ctx.store).map_err(code_string)?
    };
    let generation = target.generation.clone();
    let instance = std::env::var(ENV_INSTANCE).map_err(|_| "instance_missing".to_string())?;
    let location = std::env::var(ENV_LOCATION).map_err(|_| "location_missing".to_string())?;
    let project = ctx.root.join("project");
    if instance != "opencode-tart-242"
        || !Path::new(&location).is_absolute()
        || Path::new(&location) != project.as_path()
    {
        return Err("instance_or_location_invalid".into());
    }
    let receipt = super::pair_at(
        &ctx.store,
        serde_json::from_value(json!({
            "instance_id": instance,
            "location": location,
        }))
        .map_err(|_| "pair_request_invalid".to_string())?,
    )
    .await
    .map_err(command_string)?;
    let receipt_value = serde_json::to_value(&receipt).map_err(|_| "serialize".to_string())?;
    let scope_id = receipt_value["scope"]["scope_id"]
        .as_str()
        .ok_or("pair_scope_missing")?
        .to_owned();
    let managed = ctx.scope(&scope_id)?;
    let paths = managed.scope(&scope_id).map_err(code_string)?;
    let binding = ctx.binding(&paths)?;
    super::read_capability_metadata(&paths).map_err(code_string)?;
    let resource = ctx.resource()?;
    let (prepared, lines) =
        super::preview_at(&ctx.store, &target, &paths, &binding, &resource).map_err(code_string)?;
    verify_fixture()?;
    target_pin.verify()?;
    super::write_prepared(&ctx.store, &prepared).map_err(code_string)?;
    let status = super::status_at(&ctx.store, &ctx.plans, Some(&paths), Some(&resource))
        .map_err(code_string)?;
    let status_value = serde_json::to_value(&status).map_err(|_| "serialize".to_string())?;
    Ok(json!({
        "scope_id": scope_id,
        "epoch": receipt_value["scope"]["epoch"],
        "expires_at": receipt_value["expires_at"],
        "target_generation": generation,
        "preview_lines": lines.len(),
        "configured": status_value["configured"],
        "paired": status_value["paired"],
        "bridge_ready": status_value["bridge_ready"],
        "resource_ready": status_value["resource_ready"],
        "binding_sha256": digest_file(&paths.root.join("binding.json"))?,
        "capability_sha256": digest_file(&paths.root.join("capability.json"))?,
        "config_sha256": digest_file(&path)?,
        "config_bytes": fs::metadata(&path).map_err(|_| "config_meta".to_string())?.len(),
    }))
}

async fn accounts(ctx: &Context) -> Result<Value, String> {
    let scope_id = std::env::var(ENV_SCOPE).map_err(|_| "scope_missing".to_string())?;
    let managed = ctx.scope(&scope_id)?;
    let paths = managed.scope(&scope_id).map_err(code_string)?;
    let binding = ctx.binding(&paths)?;
    super::read_capability_metadata(&paths).map_err(code_string)?;
    let state = super::AccountsState::default();
    let listed = super::list_accounts_at(&paths, &binding, &state)
        .await
        .map_err(code_string)?;
    let listed_value = serde_json::to_value(&listed).map_err(|_| "serialize".to_string())?;
    let refs: Vec<String> = listed_value["catalog"]
        .as_array()
        .ok_or("catalog_missing")?
        .iter()
        .filter_map(|item| item["connection_ref"].as_str().map(str::to_owned))
        .collect();
    if refs.is_empty() || refs.len() > 64 {
        return Err("catalog_refs_invalid".into());
    }
    verify_fixture()?;
    let identified = super::identify_accounts_at(
        &paths,
        &binding,
        &state,
        &serde_json::from_value(json!({
            "scope_id": scope_id,
            "connection_refs": refs,
            "confirmed": true,
        }))
        .map_err(|_| "identify_request_invalid".to_string())?,
    )
    .await
    .map_err(code_string)?;
    let identified_value =
        serde_json::to_value(&identified).map_err(|_| "serialize".to_string())?;
    let projection = super::get_scope_at(&ctx.store, &scope_id)
        .await
        .map_err(command_string)?;
    let projection_value =
        serde_json::to_value(&projection).map_err(|_| "serialize".to_string())?;
    Ok(json!({
        "scope_id": scope_id,
        "selection_revision": projection_value["selection_revision"],
        "catalog_revision": projection_value["catalog_revision"],
        "listed": listed_value["catalog"],
        "identified": identified_value["catalog"],
    }))
}

async fn select(ctx: &Context) -> Result<Value, String> {
    let scope_id = std::env::var(ENV_SCOPE).map_err(|_| "scope_missing".to_string())?;
    let target_path = PathBuf::from(std::env::var_os(ENV_TARGET).ok_or("target_missing")?);
    if target_path != ctx.root.join("state/target.json") {
        return Err("target_file_invalid".into());
    }
    let paths = ctx
        .scope(&scope_id)?
        .scope(&scope_id)
        .map_err(code_string)?;
    ctx.binding(&paths)?;
    let (target_pin, raw) = FilePin::read(&target_path)?;
    if !crate::manager::no_duplicate_keys(&raw) {
        return Err("target_duplicate_key".into());
    }
    let target_value: Value = serde_json::from_slice(&raw).map_err(|_| "target_invalid")?;
    let typed: super::ManagedTarget =
        serde_json::from_value(target_value.clone()).map_err(|_| "target_invalid".to_string())?;
    match typed {
        super::ManagedTarget::Api {
            endpoint,
            provider,
            model,
            ..
        } if endpoint == "modelresponses" && provider == "a" && model == "modelresponses" => (),
        super::ManagedTarget::Subscription { model, .. } if model == "gpt-5.6-sol" => (),
        _ => return Err("target_not_fixture".into()),
    }
    let before = super::get_scope_at(&ctx.store, &scope_id)
        .await
        .map_err(command_string)?;
    let before_value = serde_json::to_value(&before).map_err(|_| "serialize".to_string())?;
    let revision = before_value["selection_revision"]
        .as_str()
        .ok_or("selection_revision_missing")?
        .to_owned();
    target_pin.verify()?;
    let after = super::select_scope_at(
        &ctx.store,
        &scope_id,
        serde_json::from_value(json!({
            "selection_revision": revision,
            "target": target_value,
        }))
        .map_err(|_| "selection_request_invalid".to_string())?,
    )
    .await
    .map_err(command_string)?;
    let after_value = serde_json::to_value(&after).map_err(|_| "serialize".to_string())?;
    if after_value["pending"]["target"] != target_value {
        return Err("selection_pending_mismatch".into());
    }
    Ok(json!({
        "scope_id": scope_id,
        "before_revision": before_value["selection_revision"],
        "after_revision": after_value["selection_revision"],
        "pending": after_value["pending"],
        "current": after_value["current"],
    }))
}

async fn status(ctx: &Context) -> Result<Value, String> {
    let scope_id = std::env::var(ENV_SCOPE).ok();
    let paths = match &scope_id {
        Some(id) => {
            let managed = ctx.scope(id)?;
            Some(managed.scope(id).map_err(code_string)?)
        }
        None => None,
    };
    let resource = ctx.resource().ok();
    let status = super::status_at(&ctx.store, &ctx.plans, paths.as_ref(), resource.as_ref())
        .map_err(code_string)?;
    let value = serde_json::to_value(&status).map_err(|_| "serialize".to_string())?;
    Ok(json!({
        "configured": value["configured"],
        "paired": value["paired"],
        "bridge_ready": value["bridge_ready"],
        "accounts_available": value["accounts_available"],
        "identify_supported": value["identify_supported"],
        "resource_ready": value["resource_ready"],
        "instance_label": value["instance_label"],
        "location": value["location"],
        "expires_at": value["expires_at"],
        "unsupported": value["unsupported"],
    }))
}

fn private_root() -> Result<PathBuf, String> {
    let root = PathBuf::from(std::env::var_os(ENV_ROOT).ok_or("root_missing")?);
    if !clean_absolute(&root) || !private_dir(&root) {
        return Err("root_not_private".into());
    }
    let nonce = std::env::var(ENV_NONCE).map_err(|_| "nonce_missing".to_string())?;
    if nonce.len() != 32
        || !nonce
            .bytes()
            .all(|b| b.is_ascii_hexdigit() && !b.is_ascii_uppercase())
    {
        return Err("nonce_invalid".into());
    }
    let marker = root.join("trial-owner");
    if !private_file(&marker) || read_private(&marker, 64)? != nonce.as_bytes() {
        return Err("owner_marker_invalid".into());
    }
    Ok(root)
}

fn private_output(root: &Path) -> Result<PathBuf, String> {
    let out = PathBuf::from(std::env::var_os(ENV_OUT).ok_or("out_missing")?);
    if !ACTIONS
        .iter()
        .any(|action| out == root.join("state").join(format!("{action}.json")))
    {
        return Err("out_outside_root".into());
    }
    let parent = out.parent().ok_or("out_invalid")?;
    if !private_dir(parent) {
        return Err("out_parent_not_private".into());
    }
    if out.exists() && !private_file(&out) {
        return Err("out_not_private".into());
    }
    Ok(out)
}

fn guard_fixture_paths(root: &Path) -> Result<(PathBuf, PathBuf, PathBuf), String> {
    let core = root.join("core");
    let config = core.join("config.toml");
    let state = core.join("state");
    let runtime = core.join("runtime");
    if !private_dir(&core) {
        return Err("core_dir_not_private".into());
    }
    if !private_dir(&state) {
        return Err("core_state_not_private".into());
    }
    if !private_dir(&runtime) {
        return Err("core_runtime_not_private".into());
    }
    if !private_file(&config) {
        return Err("core_config_not_private".into());
    }
    if !private_file(&state.join("control-token")) {
        return Err("core_token_not_private".into());
    }
    if !private_file(&root.join("bin/router")) {
        return Err("core_router_not_private".into());
    }
    Ok((config, state, runtime))
}

fn guard_router_digest(path: &Path, expected: &str) -> Result<(), String> {
    if expected.len() != 64
        || !expected
            .bytes()
            .all(|byte| byte.is_ascii_hexdigit() && !byte.is_ascii_uppercase())
    {
        return Err("core_router_digest_invalid".into());
    }
    if digest_file(path)? != expected {
        return Err("core_router_digest_mismatch".into());
    }
    Ok(())
}

fn verify_core_receipt(
    receipt: &CoreReceipt,
    router: &Path,
    state: &Path,
    control_addr: &str,
    runtime: &Path,
) -> Result<(), String> {
    if !receipt.test
        || receipt.pid <= 1
        || receipt.pid > i32::MAX as u32
        || receipt.started_at <= 0
        || receipt.version.is_empty()
        || receipt.version.len() > 128
        || receipt.commit.is_empty()
        || receipt.commit.len() > 128
        || receipt.version.chars().any(|value| value.is_control())
        || receipt.commit.chars().any(|value| value.is_control())
    {
        return Err("core_receipt_invalid".into());
    }
    if receipt.state_dir != state {
        return Err("core_receipt_state_mismatch".into());
    }
    if receipt.control_addr != control_addr {
        return Err("core_receipt_control_mismatch".into());
    }
    let data_addr = crate::paths::loopback_addr(&receipt.data_addr).map_err(code_string)?;
    if data_addr == receipt.control_addr {
        return Err("core_receipt_address_mismatch".into());
    }
    verify_core_process(receipt.pid, receipt.started_at, router)?;
    let port = control_addr
        .strip_prefix("127.0.0.1:")
        .and_then(|value| value.parse::<u16>().ok())
        .filter(|value| *value >= 1024)
        .ok_or("core_control_addr_invalid")?;
    #[cfg(target_os = "macos")]
    if !super::listener_matches(receipt.pid, port).map_err(code_string)? {
        return Err("core_control_listener_mismatch".into());
    }
    #[cfg(not(target_os = "macos"))]
    {
        let _ = port;
        return Err("core_identity_unsupported".into());
    }
    if !crate::services::lock_held(&runtime.join("core-instance.lock")).map_err(code_string)? {
        return Err("core_lock_not_held".into());
    }
    Ok(())
}

#[cfg(target_os = "macos")]
fn verify_core_process(pid: u32, started_at: i64, expected: &Path) -> Result<(), String> {
    let mut info: libc::proc_bsdinfo = unsafe { std::mem::zeroed() };
    let size = std::mem::size_of_val(&info) as i32;
    let read = unsafe {
        libc::proc_pidinfo(
            pid as i32,
            libc::PROC_PIDTBSDINFO,
            0,
            (&mut info as *mut libc::proc_bsdinfo).cast(),
            size,
        )
    };
    if read != size || info.pbi_pid != pid || info.pbi_uid != unsafe { libc::getuid() } {
        return Err("core_process_unavailable".into());
    }
    if info.pbi_start_tvsec == 0 || info.pbi_start_tvusec >= 1_000_000 {
        return Err("core_process_start_invalid".into());
    }
    let birth_ms = info.pbi_start_tvsec as i64 * 1000 + info.pbi_start_tvusec as i64 / 1000;
    let now_ms = now_millis()?;
    if started_at < birth_ms
        || started_at > now_ms + 5_000
        || started_at - birth_ms > MAX_START_AGE_MS
    {
        return Err("core_process_start_mismatch".into());
    }
    if process_path(pid)? != expected {
        return Err("core_process_path_mismatch".into());
    }
    Ok(())
}

#[cfg(target_os = "macos")]
fn process_path(pid: u32) -> Result<PathBuf, String> {
    let mut raw = [0u8; libc::PROC_PIDPATHINFO_MAXSIZE as usize];
    let count =
        unsafe { libc::proc_pidpath(pid as i32, raw.as_mut_ptr().cast(), raw.len() as u32) };
    if count <= 0 || count as usize >= raw.len() {
        return Err("core_process_path_unavailable".into());
    }
    let bytes = CStr::from_bytes_until_nul(&raw)
        .map_err(|_| "core_process_path_invalid".to_string())?
        .to_bytes();
    if bytes.is_empty() {
        return Err("process_path_invalid".into());
    }
    Ok(PathBuf::from(OsStr::from_bytes(bytes)))
}

#[cfg(not(target_os = "macos"))]
fn process_path(_: u32) -> Result<PathBuf, String> {
    Err("core_identity_unsupported".into())
}

#[cfg(not(target_os = "macos"))]
fn verify_core_process(_: u32, _: i64, _: &Path) -> Result<(), String> {
    Err("core_identity_unsupported".into())
}

fn now_millis() -> Result<i64, String> {
    let now = SystemTime::now()
        .duration_since(UNIX_EPOCH)
        .map_err(|_| "clock_invalid".to_string())?;
    i64::try_from(now.as_millis()).map_err(|_| "clock_invalid".to_string())
}

fn guard_settings(settings: &Settings, root: &Path) -> Result<(), String> {
    let router = PathBuf::from(&settings.router_path);
    let config = settings.config_path.as_deref().map(PathBuf::from);
    let state = settings.state_dir.as_deref().map(PathBuf::from);
    if settings.auto_start_core
        || settings.router_source != RouterSource::Custom
        || router != root.join("bin/router")
        || config.as_ref() != Some(&root.join("core/config.toml"))
        || state.as_ref() != Some(&root.join("core/state"))
        || !private_file(&router)
    {
        return Err("settings_outside_probe_root".into());
    }
    Ok(())
}

fn clean_absolute(path: &Path) -> bool {
    path.is_absolute()
        && path.to_str().is_some_and(|value| {
            !value.chars().any(char::is_control)
                && !value.split('/').any(|part| part == "." || part == "..")
        })
}

fn private_dir(path: &Path) -> bool {
    if !clean_absolute(path) || fs::canonicalize(path).ok().as_deref() != Some(path) {
        return false;
    }
    for ancestor in path.ancestors() {
        match fs::symlink_metadata(ancestor) {
            Ok(meta) => {
                if meta.file_type().is_symlink() {
                    return false;
                }
                if ancestor == path
                    && (!meta.is_dir()
                        || meta.uid() != unsafe { libc::getuid() }
                        || meta.mode() & 0o077 != 0)
                {
                    return false;
                }
            }
            Err(_) => return false,
        }
    }
    true
}

fn private_file(path: &Path) -> bool {
    path.parent().is_some_and(private_dir)
        && fs::symlink_metadata(path).is_ok_and(|meta| valid_file(&meta))
}

fn valid_file(meta: &fs::Metadata) -> bool {
    meta.is_file()
        && meta.uid() == unsafe { libc::getuid() }
        && meta.mode() & 0o077 == 0
        && meta.nlink() == 1
}

struct Pin {
    path: PathBuf,
    dir: bool,
    identity: (u64, u64),
}

impl Pin {
    fn capture(path: &Path, dir: bool) -> Result<Self, String> {
        if !(if dir {
            private_dir(path)
        } else {
            private_file(path)
        }) {
            return Err("fixture_path_not_private".into());
        }
        let meta = fs::symlink_metadata(path).map_err(|_| "fixture_path_missing")?;
        Ok(Self {
            path: path.to_owned(),
            dir,
            identity: (meta.dev(), meta.ino()),
        })
    }

    fn verify(&self) -> Result<(), String> {
        if Self::capture(&self.path, self.dir)?.identity != self.identity {
            return Err("fixture_path_replaced".into());
        }
        Ok(())
    }
}

struct FilePin {
    pin: Pin,
    digest: String,
}

impl FilePin {
    fn read(path: &Path) -> Result<(Self, Vec<u8>), String> {
        let pin = Pin::capture(path, false)?;
        let raw = read_pinned(&pin, MAX_JSON)?;
        pin.verify()?;
        let digest =
            crate::manager::hash::sha256_reader(raw.as_slice()).map_err(|_| "fixture_digest")?;
        Ok((Self { pin, digest }, raw))
    }

    fn verify(&self) -> Result<(), String> {
        let (current, _) = Self::read(&self.pin.path)?;
        if current.pin.identity != self.pin.identity || current.digest != self.digest {
            return Err("fixture_file_changed".into());
        }
        Ok(())
    }
}

fn read_private(path: &Path, limit: usize) -> Result<Vec<u8>, String> {
    read_pinned(&Pin::capture(path, false)?, limit)
}

fn read_pinned(pin: &Pin, limit: usize) -> Result<Vec<u8>, String> {
    let parent =
        super::Directory::open(pin.path.parent().ok_or("private_open")?).map_err(code_string)?;
    if !parent.missing.is_empty() {
        return Err("private_parent_missing".into());
    }
    let file = super::open_at(
        &parent.file,
        pin.path.file_name().ok_or("private_open")?,
        libc::O_RDONLY,
        0,
    )
    .map_err(|_| "private_open")?;
    let meta = file.metadata().map_err(|_| "private_open")?;
    if !valid_file(&meta)
        || (meta.dev(), meta.ino()) != pin.identity
        || super::reject_acl(&file).is_err()
    {
        return Err("private_open_invalid".into());
    }
    let mut raw = Vec::new();
    file.take(limit as u64 + 1)
        .read_to_end(&mut raw)
        .map_err(|_| "private_read".to_string())?;
    if raw.len() > limit {
        return Err("private_file_too_large".into());
    }
    parent.validate().map_err(code_string)?;
    pin.verify()?;
    Ok(raw)
}

fn read_private_json(path: &Path) -> Result<Value, String> {
    let raw = read_private(path, MAX_JSON)?;
    if !crate::manager::no_duplicate_keys(&raw) {
        return Err("private_json_duplicate_key".into());
    }
    serde_json::from_slice(&raw).map_err(|_| "private_json_invalid".to_string())
}

fn write_private_json(path: &Path, value: &Value) -> Result<(), String> {
    let raw = serde_json::to_vec(value).map_err(|_| "serialize".to_string())?;
    if raw.len() > MAX_JSON {
        return Err("result_too_large".into());
    }
    let parent = path.parent().ok_or("out_invalid")?;
    let temp = parent.join(format!(
        ".{}.{}.tmp",
        path.file_name()
            .and_then(|name| name.to_str())
            .unwrap_or("result"),
        std::process::id()
    ));
    if temp.exists() {
        return Err("temp_exists".into());
    }
    let mut file = OpenOptions::new()
        .write(true)
        .create_new(true)
        .mode(0o600)
        .custom_flags(libc::O_NOFOLLOW)
        .open(&temp)
        .map_err(|_| "result_open".to_string())?;
    file.write_all(&raw)
        .map_err(|_| "result_write".to_string())?;
    file.sync_all().map_err(|_| "result_sync".to_string())?;
    fs::rename(&temp, path).map_err(|_| "result_rename".to_string())?;
    fs::set_permissions(path, fs::Permissions::from_mode(0o600))
        .map_err(|_| "result_mode".to_string())?;
    Ok(())
}

fn digest_file(path: &Path) -> Result<String, String> {
    let file = OpenOptions::new()
        .read(true)
        .custom_flags(libc::O_NOFOLLOW | libc::O_NONBLOCK)
        .open(path)
        .map_err(|_| "digest_open".to_string())?;
    crate::manager::hash::sha256_reader(file).map_err(|_| "digest_read".to_string())
}

fn code_string(code: Code) -> String {
    serde_json::to_value(code)
        .ok()
        .and_then(|value| value.as_str().map(str::to_owned))
        .unwrap_or_else(|| "native_error".into())
}

fn command_string(error: super::CommandError) -> String {
    serde_json::to_value(error)
        .ok()
        .and_then(|value| value.as_str().map(str::to_owned))
        .unwrap_or_else(|| "native_error".into())
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::os::fd::AsRawFd;

    /// Test-only mirror of the parent module's private `process_start_identity`.
    /// Returns the kernel-reported birth (seconds, microseconds) for `pid` so
    /// receipt fixtures can anchor `started_at` to real process age instead of
    /// `now_millis()`, which drifts past MAX_START_AGE_MS in long serial runs.
    #[cfg(target_os = "macos")]
    fn current_process_birth() -> Result<(u64, u64), String> {
        let pid = std::process::id();
        if pid == 0 || pid > i32::MAX as u32 {
            return Err("test_process_pid_invalid".into());
        }
        let mut info: libc::proc_bsdinfo = unsafe { std::mem::zeroed() };
        let size = std::mem::size_of_val(&info) as i32;
        let read = unsafe {
            libc::proc_pidinfo(
                pid as i32,
                libc::PROC_PIDTBSDINFO,
                0,
                (&mut info as *mut libc::proc_bsdinfo).cast(),
                size,
            )
        };
        if read != size
            || info.pbi_pid != pid
            || info.pbi_uid != unsafe { libc::getuid() }
            || info.pbi_start_tvsec == 0
            || info.pbi_start_tvusec >= 1_000_000
        {
            return Err("test_process_birth_unavailable".into());
        }
        Ok((info.pbi_start_tvsec, info.pbi_start_tvusec))
    }

    fn temp_root() -> PathBuf {
        static NEXT: std::sync::atomic::AtomicU64 = std::sync::atomic::AtomicU64::new(0);
        let serial = NEXT.fetch_add(1, std::sync::atomic::Ordering::Relaxed);
        let base = std::fs::canonicalize(std::env::temp_dir())
            .unwrap()
            .join(format!(
                "managed-probe-test-{}-{serial}",
                std::process::id()
            ));
        fs::create_dir(&base).unwrap();
        fs::set_permissions(&base, fs::Permissions::from_mode(0o700)).unwrap();
        base
    }

    #[test]
    fn private_tree_rejects_group_or_world_access() {
        let root = temp_root();
        assert!(private_dir(&root));
        fs::set_permissions(&root, fs::Permissions::from_mode(0o750)).unwrap();
        assert!(!private_dir(&root));
        fs::remove_dir_all(&root).unwrap();
    }

    #[test]
    fn private_file_rejects_links_and_bad_modes() {
        let root = temp_root();
        let file = root.join("f");
        fs::write(&file, b"x").unwrap();
        fs::set_permissions(&file, fs::Permissions::from_mode(0o600)).unwrap();
        assert!(private_file(&file));
        fs::set_permissions(&file, fs::Permissions::from_mode(0o644)).unwrap();
        assert!(!private_file(&file));
        fs::set_permissions(&file, fs::Permissions::from_mode(0o600)).unwrap();
        std::os::unix::fs::symlink(&file, root.join("link")).unwrap();
        assert!(!private_file(&root.join("link")));
        fs::remove_dir_all(&root).unwrap();
    }

    #[test]
    fn result_writer_is_private_and_bounded() {
        let root = temp_root();
        let state = root.join("state");
        fs::create_dir(&state).unwrap();
        fs::set_permissions(&state, fs::Permissions::from_mode(0o700)).unwrap();
        let out = state.join("result.json");
        write_private_json(&out, &json!({"ok": true})).unwrap();
        let meta = fs::symlink_metadata(&out).unwrap();
        assert!(meta.is_file());
        assert_eq!(meta.mode() & 0o777, 0o600);
        assert_eq!(fs::read(&out).unwrap(), br#"{"ok":true}"#);
        fs::remove_dir_all(&root).unwrap();
    }

    #[test]
    fn actions_are_fixed() {
        assert_eq!(ACTIONS, ["prepare", "accounts", "select", "status"]);
        assert!(!ACTIONS.contains(&"shell"));
    }

    fn private_write(path: &Path, raw: &[u8]) {
        let mut file = OpenOptions::new()
            .write(true)
            .create_new(true)
            .mode(0o600)
            .custom_flags(libc::O_NOFOLLOW)
            .open(path)
            .unwrap();
        file.write_all(raw).unwrap();
        file.sync_all().unwrap();
    }

    fn fixture_paths() -> (PathBuf, PathBuf, PathBuf, PathBuf) {
        let root = temp_root();
        for rel in ["bin", "core", "core/state", "core/runtime"] {
            let path = root.join(rel);
            fs::create_dir_all(&path).unwrap();
            fs::set_permissions(&path, fs::Permissions::from_mode(0o700)).unwrap();
        }
        let config = root.join("core/config.toml");
        private_write(
            &config,
            b"schema_version=4\n[server]\ncontrol_addr='127.0.0.1:18788'\n",
        );
        private_write(
            &root.join("core/state/control-token"),
            b"A".repeat(43).as_slice(),
        );
        let exe = std::fs::read(std::env::current_exe().unwrap()).unwrap();
        private_write(&root.join("bin/router"), &exe);
        private_write(&root.join("bin/sluice-gui"), b"fixture");
        private_write(&root.join("core/runtime/core-instance.lock"), b"lock");
        let state = root.join("core/state");
        let runtime = root.join("core/runtime");
        (root, config, state, runtime)
    }

    #[test]
    fn fixture_paths_accept_private_tree_and_reject_symlinks() {
        let (root, config, state, runtime) = fixture_paths();
        assert!(guard_fixture_paths(&root).is_ok());
        let moved = root.join("core/config.real");
        fs::rename(&config, &moved).unwrap();
        std::os::unix::fs::symlink(&moved, &config).unwrap();
        assert_eq!(
            guard_fixture_paths(&root).unwrap_err(),
            "core_config_not_private"
        );
        fs::remove_file(&config).unwrap();
        fs::rename(&moved, &config).unwrap();

        fs::rename(&state, root.join("core/state.real")).unwrap();
        std::os::unix::fs::symlink(root.join("core/state.real"), &state).unwrap();
        assert_eq!(
            guard_fixture_paths(&root).unwrap_err(),
            "core_state_not_private"
        );
        fs::remove_file(&state).unwrap();
        fs::rename(root.join("core/state.real"), &state).unwrap();

        fs::rename(&runtime, root.join("core/runtime.real")).unwrap();
        std::os::unix::fs::symlink(root.join("core/runtime.real"), &runtime).unwrap();
        assert_eq!(
            guard_fixture_paths(&root).unwrap_err(),
            "core_runtime_not_private"
        );

        fs::remove_dir_all(&root).unwrap();
    }

    #[test]
    fn router_digest_must_match_the_staged_binary() {
        let (root, _, _, _) = fixture_paths();
        let digest = digest_file(&root.join("bin/router")).unwrap();
        assert!(guard_router_digest(&root.join("bin/router"), &digest).is_ok());
        assert_eq!(
            guard_router_digest(&root.join("bin/router"), &("0".repeat(64))).unwrap_err(),
            "core_router_digest_mismatch"
        );
        fs::remove_dir_all(&root).unwrap();
    }

    #[test]
    fn pinned_file_rejects_identical_replacement_and_linked_parent() {
        let (root, config, _, _) = fixture_paths();
        let (pin, bytes) = FilePin::read(&config).unwrap();
        assert!(pin.verify().is_ok());
        fs::rename(&config, root.join("old-config")).unwrap();
        private_write(&config, &bytes);
        assert!(pin.verify().is_err());
        fs::rename(root.join("core"), root.join("moved")).unwrap();
        std::os::unix::fs::symlink(root.join("moved"), root.join("core")).unwrap();
        assert!(FilePin::read(&config).is_err());
        fs::remove_dir_all(&root).unwrap();
    }

    #[cfg(target_os = "macos")]
    #[test]
    fn pinned_listener_rejects_rebind_even_in_same_process() {
        let old = std::net::TcpListener::bind("127.0.0.1:0").unwrap();
        let addr = v4(old.local_addr().unwrap()).unwrap();
        let pid = std::process::id();
        let pin = ListenerPin::new(pid, addr).unwrap();
        assert!(pin.verify(pid).is_ok());
        drop(old);
        let _new = std::net::TcpListener::bind(addr).unwrap();
        assert!(pin.verify(pid).is_err());
    }

    #[cfg(target_os = "macos")]
    #[test]
    fn socket_proof_requires_the_accepted_end_of_this_exact_connection() {
        let listener = std::net::TcpListener::bind("127.0.0.1:0").unwrap();
        let server = v4(listener.local_addr().unwrap()).unwrap();
        let client = TcpStream::connect(server).unwrap();
        let peer = v4(client.local_addr().unwrap()).unwrap();
        let pid = std::process::id();
        assert_eq!(core_socket(pid, server, Some(peer)).unwrap(), None);
        let (accepted, _) = listener.accept().unwrap();
        assert!(core_socket(pid, server, Some(peer)).unwrap().is_some());
        drop(accepted);
        assert_eq!(core_socket(pid, server, Some(peer)).unwrap(), None);
    }

    #[cfg(target_os = "macos")]
    #[test]
    fn core_receipt_binds_pid_start_executable_listener_and_lock() {
        let root = temp_root();
        let state = root.join("state");
        fs::create_dir(&state).unwrap();
        fs::set_permissions(&state, fs::Permissions::from_mode(0o700)).unwrap();
        let runtime = root.join("runtime");
        fs::create_dir(&runtime).unwrap();
        fs::set_permissions(&runtime, fs::Permissions::from_mode(0o700)).unwrap();
        let lock_path = runtime.join("core-instance.lock");
        private_write(&lock_path, b"lock");
        let lock = OpenOptions::new()
            .read(true)
            .write(true)
            .open(&lock_path)
            .unwrap();
        assert_eq!(
            unsafe { libc::flock(lock.as_raw_fd(), libc::LOCK_EX | libc::LOCK_NB) },
            0
        );
        let listener = std::net::TcpListener::bind("127.0.0.1:0").unwrap();
        let control_addr = format!("127.0.0.1:{}", listener.local_addr().unwrap().port());
        let exe = std::env::current_exe().unwrap();
        // Derive claimed start from the kernel-reported birth of this PID so the
        // positive path cannot age past MAX_START_AGE_MS during long serial runs.
        let (birth_sec, birth_usec) =
            current_process_birth().expect("kernel birth identity for current test process");
        let started = birth_sec as i64 * 1000 + birth_usec as i64 / 1000;
        let receipt = CoreReceipt {
            pid: std::process::id(),
            started_at: started,
            version: "dev".into(),
            commit: "none".into(),
            control_addr: control_addr.clone(),
            data_addr: "127.0.0.1:65000".into(),
            state_dir: state.clone(),
            test: true,
        };
        verify_core_receipt(&receipt, &exe, &state, &control_addr, &runtime)
            .expect("positive core receipt binds pid/start/executable/listener/lock");

        let mut bad = receipt.clone();
        bad.test = false;
        assert_eq!(
            verify_core_receipt(&bad, &exe, &state, &control_addr, &runtime).unwrap_err(),
            "core_receipt_invalid"
        );
        let mut bad = receipt.clone();
        bad.state_dir = root.join("other");
        assert_eq!(
            verify_core_receipt(&bad, &exe, &state, &control_addr, &runtime).unwrap_err(),
            "core_receipt_state_mismatch"
        );
        let mut bad = receipt.clone();
        bad.control_addr = "127.0.0.1:65001".into();
        assert_eq!(
            verify_core_receipt(&bad, &exe, &state, &control_addr, &runtime).unwrap_err(),
            "core_receipt_control_mismatch"
        );
        assert_eq!(
            verify_core_receipt(
                &receipt,
                Path::new("/bin/sh"),
                &state,
                &control_addr,
                &runtime
            )
            .unwrap_err(),
            "core_process_path_mismatch"
        );
        let mut bad = receipt.clone();
        bad.pid = 999_999;
        assert_eq!(
            verify_core_receipt(&bad, &exe, &state, &control_addr, &runtime).unwrap_err(),
            "core_process_unavailable"
        );
        let mut bad = receipt.clone();
        bad.started_at = started - 600_000;
        assert_eq!(
            verify_core_receipt(&bad, &exe, &state, &control_addr, &runtime).unwrap_err(),
            "core_process_start_mismatch"
        );

        unsafe { libc::flock(lock.as_raw_fd(), libc::LOCK_UN) };
        drop(lock);
        assert_eq!(
            verify_core_receipt(&receipt, &exe, &state, &control_addr, &runtime).unwrap_err(),
            "core_lock_not_held"
        );
        drop(listener);
        assert_eq!(
            verify_core_receipt(&receipt, &exe, &state, &control_addr, &runtime).unwrap_err(),
            "core_control_listener_mismatch"
        );
        fs::remove_dir_all(&root).unwrap();
    }
}
