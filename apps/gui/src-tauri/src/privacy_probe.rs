//! Separate debug-only native privacy trial; never uses the historical C4 Guard.

use crate::{error::Code, settings::Settings};
use serde::{Deserialize, Serialize};
use std::{
    ffi::CString,
    fs,
    io::{Read, Write},
    os::{
        fd::{AsRawFd, FromRawFd},
        unix::fs::MetadataExt,
    },
    path::{Path, PathBuf},
    sync::Mutex,
};
use tauri::Manager;

pub const IDENTIFIER: &str = "local.modelrouter.gui.privacy-native";
const PARENT: &str = "/private/var/folders/lx/sc42h4m17l905svhlfzj8p380000gn/T/opencode";
const STEPS: &[&str] = &[
    "mounted",
    "saved",
    "preview",
    "ordinary",
    "stream",
    "tools",
    "observed",
    "cleared",
    "cancelled",
    "unloaded",
    "cleanup",
];
fn invalid() -> Code {
    Code::SettingsInvalid
}
fn hex(value: &str, n: usize) -> bool {
    value.len() == n
        && value
            .bytes()
            .all(|b| b.is_ascii_digit() || (b'a'..=b'f').contains(&b))
}
fn activation(root: Option<&str>, nonce: Option<&str>, competing: bool) -> Result<bool, Code> {
    match (root, nonce) {
        (None, None) => Ok(false),
        (Some(root), Some(nonce))
            if !competing && Path::new(root).is_absolute() && hex(nonce, 32) =>
        {
            Ok(true)
        }
        _ => Err(invalid()),
    }
}
fn trial_window(config: &tauri::utils::config::Config) -> Result<(), Code> {
    if config.identifier != IDENTIFIER
        || !matches!(config.app.windows.as_slice(),[w] if w.label=="main" && !w.create)
    {
        return Err(invalid());
    }
    Ok(())
}
#[derive(Clone, Debug, PartialEq, Eq, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct Manifest {
    version: u8,
    nonce: String,
    device: u64,
    inode: u64,
    source_sha256: String,
    host_sha256: String,
    gui_sha256: String,
    artifact_sha256: String,
    config: String,
    state: String,
    data_port: u16,
    control_port: u16,
    upstream_port: u16,
    parent_pid: u32,
    command: String,
}
#[derive(Clone, Debug)]
pub struct Guard {
    root: PathBuf,
    manifest: Manifest,
    identity: (u64, u64),
    manifest_bytes: Vec<u8>,
    pins: Vec<(PathBuf, (u64, u64))>,
    files: Vec<FilePin>,
    proof: std::sync::Arc<Mutex<Option<(u64, u64, String)>>>,
}
#[derive(Clone, Debug, PartialEq, Eq)]
struct FilePin {
    path: PathBuf,
    identity: (u64, u64),
    size: u64,
    modified: (i64, i64),
}
impl PartialEq for Guard {
    fn eq(&self, other: &Self) -> bool {
        self.root == other.root
            && self.manifest == other.manifest
            && self.identity == other.identity
            && self.pins == other.pins
            && self.files == other.files
    }
}
impl Eq for Guard {}
fn identity(meta: &fs::Metadata) -> (u64, u64) {
    (meta.dev(), meta.ino())
}
fn private(meta: &fs::Metadata, directory: bool) -> bool {
    meta.uid() == unsafe { libc::getuid() }
        && meta.mode() & 0o7077 == 0
        && if directory {
            meta.is_dir()
        } else {
            meta.is_file() && meta.nlink() == 1
        }
}
fn denied() -> std::io::Error {
    std::io::ErrorKind::PermissionDenied.into()
}
impl Guard {
    fn open(&self, path: &Path, directory: bool) -> std::io::Result<fs::File> {
        let s = path.to_str().ok_or_else(denied)?;
        if !path.is_absolute()
            || !path.starts_with(&self.root)
            || s.split('/').any(|v| v == "." || v == "..")
            || s.chars().any(char::is_control)
        {
            return Err(denied());
        }
        let mut fd = fs::File::open("/")?;
        let mut absolute = PathBuf::from("/");
        let parts: Vec<_> = path.components().skip(1).collect();
        for (index, part) in parts.iter().enumerate() {
            absolute.push(part.as_os_str());
            let name = CString::new(part.as_os_str().as_encoded_bytes()).map_err(|_| denied())?;
            let dir = index + 1 != parts.len() || directory;
            let raw = unsafe {
                libc::openat(
                    fd.as_raw_fd(),
                    name.as_ptr(),
                    libc::O_RDONLY
                        | libc::O_NOFOLLOW
                        | libc::O_NONBLOCK
                        | libc::O_CLOEXEC
                        | if dir { libc::O_DIRECTORY } else { 0 },
                )
            };
            if raw < 0 {
                return Err(denied());
            }
            let next = unsafe { fs::File::from_raw_fd(raw) };
            let meta = next.metadata()?;
            let named = fs::symlink_metadata(&absolute)?;
            if identity(&meta) != identity(&named)
                || absolute.starts_with(&self.root) && !private(&meta, dir)
                || absolute == self.root && identity(&meta) != self.identity
            {
                return Err(denied());
            }
            fd = next;
        }
        Ok(fd)
    }
    pub fn read(&self, path: &Path, limit: usize) -> std::io::Result<Vec<u8>> {
        self.check().map_err(|_| denied())?;
        self.read_unchecked(path, limit)
    }
    fn read_unchecked(&self, path: &Path, limit: usize) -> std::io::Result<Vec<u8>> {
        let mut f = self.open(path, false)?;
        let before = f.metadata()?;
        let mut bytes = Vec::new();
        (&mut f).take(limit as u64 + 1).read_to_end(&mut bytes)?;
        let after = self.open(path, false)?.metadata()?;
        if bytes.len() > limit
            || identity(&before) != identity(&after)
            || before.len() != after.len()
            || before.mtime() != after.mtime()
            || before.mtime_nsec() != after.mtime_nsec()
        {
            return Err(denied());
        }
        Ok(bytes)
    }
    pub fn check(&self) -> Result<(), Code> {
        self.open(&self.root, true).map_err(|_| invalid())?;
        if self
            .read_unchecked(&self.root.join("native-manifest.json"), 16384)
            .map_err(|_| invalid())?
            != self.manifest_bytes
        {
            return Err(invalid());
        }
        for dir in [
            "home",
            "config",
            "container",
            "bin",
            "logs",
            "webview",
            "artifacts",
        ] {
            self.open(&self.root.join(dir), true)
                .map_err(|_| invalid())?;
        }
        for (path, pin) in &self.pins {
            let meta = self
                .open(path, true)
                .map_err(|_| invalid())?
                .metadata()
                .map_err(|_| invalid())?;
            if identity(&meta) != *pin {
                return Err(invalid());
            }
        }
        for pin in &self.files {
            if self.file_pin(&pin.path)? != *pin {
                return Err(invalid());
            }
        }
        Ok(())
    }
    fn file_pin(&self, path: &Path) -> Result<FilePin, Code> {
        let m = self
            .open(path, false)
            .map_err(|_| invalid())?
            .metadata()
            .map_err(|_| invalid())?;
        Ok(FilePin {
            path: path.into(),
            identity: identity(&m),
            size: m.len(),
            modified: (m.mtime(), m.mtime_nsec()),
        })
    }
    pub fn home(&self) -> PathBuf {
        self.root.join("home")
    }
    pub fn app_config(&self) -> PathBuf {
        self.home()
            .join("Library/Application Support")
            .join(IDENTIFIER)
    }
    pub fn logs(&self) -> PathBuf {
        self.root.join("logs")
    }
    pub fn webview(&self) -> PathBuf {
        self.root.join("webview")
    }
    pub fn state(&self) -> PathBuf {
        self.root.join(&self.manifest.state)
    }
    pub fn config(&self) -> PathBuf {
        self.root.join(&self.manifest.config)
    }
    pub fn settings(&self, value: &Settings) -> Result<(), Code> {
        self.check()?;
        if !value.router_path.is_empty()
            || value.auto_start_core
            || value.config_path.as_deref().map(Path::new) != Some(self.config().as_path())
            || value.state_dir.as_deref().map(Path::new) != Some(self.state().as_path())
        {
            return Err(invalid());
        }
        self.open(&self.state(), true).map_err(|_| invalid())?;
        let expected=format!("schema_version = 4\n[server]\ndata_addr = \"127.0.0.1:{}\"\ncontrol_addr = \"127.0.0.1:{}\"\n",self.manifest.data_port,self.manifest.control_port);
        if self
            .read_unchecked(&self.config(), 1024)
            .map_err(|_| invalid())?
            != expected.as_bytes()
        {
            return Err(invalid());
        }
        Ok(())
    }
    pub fn location(&self, home: &Path, path: &Path) -> Result<(), Code> {
        self.check()?;
        if home != self.home() || path != self.app_config().join("gui-settings.json") {
            return Err(invalid());
        }
        self.open(&self.app_config(), true).map_err(|_| invalid())?;
        Ok(())
    }
    pub fn address(&self) -> Result<String, Code> {
        self.check()?;
        Ok(format!("127.0.0.1:{}", self.manifest.control_port))
    }
    pub fn activate(config: &tauri::utils::config::Config) -> Result<Option<Self>, Code> {
        for name in ["MODELROUTER_NATIVE_ROOT", "MODELROUTER_NATIVE_NONCE"] {
            if std::env::var_os(name).is_some() && std::env::var(name).is_err() {
                return Err(invalid());
            }
        }
        let root = std::env::var("MODELROUTER_NATIVE_ROOT").ok();
        let nonce = std::env::var("MODELROUTER_NATIVE_NONCE").ok();
        let competing = [
            "GUI_LIFECYCLE_ROOT",
            "GUI_LIFECYCLE_INSTANCE",
            "GUI_C4_TRIAL_ROOT",
            "GUI_C4_ACCEPTANCE",
            "GUI_C3_PROBE",
            "GUI_G0_PROBE",
            "GUI_G1_PROBE",
            "GUI_G2_PROBE",
        ]
        .iter()
        .any(|n| std::env::var_os(n).is_some())
            || std::env::args().nth(1).is_some();
        if !activation(root.as_deref(), nonce.as_deref(), competing)? {
            return Ok(None);
        }
        let root = PathBuf::from(root.ok_or_else(invalid)?);
        let nonce = nonce.ok_or_else(invalid)?;
        trial_window(config)?;
        if root.parent() != Some(Path::new(PARENT))
            || root.file_name().and_then(|n| n.to_str()) != Some(format!("native-{nonce}").as_str())
        {
            return Err(invalid());
        }
        let parent = fs::symlink_metadata(PARENT).map_err(|_| invalid())?;
        if !parent.is_dir()
            || parent.uid() != unsafe { libc::getuid() }
            || parent.mode() & 0o7022 != 0
        {
            return Err(invalid());
        }
        let info = fs::symlink_metadata(&root).map_err(|_| invalid())?;
        if !private(&info, true) {
            return Err(invalid());
        }
        // Bootstrap only through the no-follow reader, before Builder/plugins.
        let dummy = Manifest {
            version: 0,
            nonce: String::new(),
            device: 0,
            inode: 0,
            source_sha256: String::new(),
            host_sha256: String::new(),
            gui_sha256: String::new(),
            artifact_sha256: String::new(),
            config: String::new(),
            state: String::new(),
            data_port: 0,
            control_port: 0,
            upstream_port: 0,
            parent_pid: 0,
            command: String::new(),
        };
        let mut guard = Self {
            root,
            manifest: dummy,
            identity: identity(&info),
            manifest_bytes: Vec::new(),
            pins: Vec::new(),
            files: Vec::new(),
            proof: Default::default(),
        };
        guard.manifest_bytes = guard
            .read_unchecked(&guard.root.join("native-manifest.json"), 16384)
            .map_err(|_| invalid())?;
        guard.manifest = serde_json::from_slice(&guard.manifest_bytes).map_err(|_| invalid())?;
        let m = &guard.manifest;
        if m.version != 1
            || m.nonce != nonce
            || (m.device, m.inode) != guard.identity
            || m.command != "init-serve"
            || m.config != "config/core.toml"
            || m.state != "container/application/state"
            || m.parent_pid < 2
            || [m.data_port, m.control_port, m.upstream_port]
                .iter()
                .any(|p| *p < 1024)
            || m.data_port == m.control_port
            || m.control_port == m.upstream_port
            || m.data_port == m.upstream_port
            || [
                &m.source_sha256,
                &m.host_sha256,
                &m.gui_sha256,
                &m.artifact_sha256,
            ]
            .iter()
            .any(|s| !hex(s, 64))
        {
            return Err(invalid());
        }
        guard.check()?;
        for (name, expected, keys) in [
            (
                "source-manifest.json",
                &m.source_sha256,
                &["files", "sha256", "head", "dirty", "scope", "deleted"][..],
            ),
            (
                "native-artifacts.json",
                &m.artifact_sha256,
                &["files", "sha256"][..],
            ),
        ] {
            let proof: serde_json::Value = serde_json::from_slice(
                &guard
                    .read_unchecked(&guard.root.join(name), 8 * 1024 * 1024)
                    .map_err(|_| invalid())?,
            )
            .map_err(|_| invalid())?;
            let map = proof.as_object().ok_or_else(invalid)?;
            if map.len() != keys.len()
                || keys.iter().any(|key| !map.contains_key(*key))
                || proof["sha256"].as_str() != Some(expected)
            {
                return Err(invalid());
            }
        }
        if std::env::var_os("HOME").map(PathBuf::from) != Some(guard.home())
            || std::env::var("ROUTER_TEST_INSTANCE").as_deref() != Ok("1")
        {
            return Err(invalid());
        }
        for (path, hash) in [
            (guard.root.join("bin/native-core"), &m.host_sha256),
            (guard.root.join("bin/privacy-gui"), &m.gui_sha256),
        ] {
            if sha256(
                &guard
                    .read_unchecked(&path, 512 * 1024 * 1024)
                    .map_err(|_| invalid())?,
            )? != *hash
            {
                return Err(invalid());
            }
        }
        let own =
            fs::metadata(std::env::current_exe().map_err(|_| invalid())?).map_err(|_| invalid())?;
        if identity(&own)
            != identity(
                &guard
                    .open(&guard.root.join("bin/privacy-gui"), false)
                    .map_err(|_| invalid())?
                    .metadata()
                    .map_err(|_| invalid())?,
            )
        {
            return Err(invalid());
        }
        let settings: Settings = serde_json::from_slice(
            &guard
                .read(&guard.app_config().join("gui-settings.json"), 65536)
                .map_err(|_| invalid())?,
        )
        .map_err(|_| invalid())?;
        guard.settings(&settings)?;
        for path in [
            guard.home(),
            guard.root.join("config"),
            guard.root.join("container"),
            guard.root.join("bin"),
            guard.logs(),
            guard.root.join("webview"),
            guard.root.join("artifacts"),
            guard.home().join("Library"),
            guard.home().join("Library/Application Support"),
            guard.app_config(),
            guard.root.join("container/application"),
            guard.state(),
            guard.state().join("privacy"),
        ] {
            let pin = identity(
                &guard
                    .open(&path, true)
                    .map_err(|_| invalid())?
                    .metadata()
                    .map_err(|_| invalid())?,
            );
            guard.pins.push((path, pin));
        }
        for path in [
            guard.config(),
            guard.app_config().join("gui-settings.json"),
            guard.state().join("control-token"),
            guard.state().join("data-token"),
            guard.root.join("source-manifest.json"),
            guard.root.join("native-artifacts.json"),
            guard.root.join("native-ready.json"),
            guard.root.join("native-ready-complete"),
            guard.root.join("native-child.json"),
        ] {
            guard.files.push(guard.file_pin(&path)?);
        }
        Ok(Some(guard))
    }
    pub async fn authenticate(&self) -> Result<(), Code> {
        self.read(&self.root.join("native-ready-complete"), 0)
            .map_err(|_| invalid())?;
        #[derive(Deserialize)]
        #[serde(deny_unknown_fields)]
        struct Ready {
            nonce: String,
            source_sha256: String,
            host_sha256: String,
            pid: u32,
        }
        let ready: Ready = serde_json::from_slice(
            &self
                .read(&self.root.join("native-ready.json"), 4096)
                .map_err(|_| invalid())?,
        )
        .map_err(|_| invalid())?;
        #[derive(Deserialize)]
        #[serde(deny_unknown_fields)]
        struct Child {
            nonce: String,
            pid: u32,
        }
        let child: Child = serde_json::from_slice(
            &self
                .read(&self.root.join("native-child.json"), 4096)
                .map_err(|_| invalid())?,
        )
        .map_err(|_| invalid())?;
        if ready.nonce != self.manifest.nonce
            || child.nonce != ready.nonce
            || child.pid != ready.pid
            || ready.pid < 2
            || ready.source_sha256 != self.manifest.source_sha256
            || ready.host_sha256 != self.manifest.host_sha256
            || unsafe { libc::kill(ready.pid as i32, 0) } != 0
        {
            return Err(invalid());
        }
        // No availability probe: the trusted host's post-bind receipt must exist
        // before the first authenticated request can contact these ports.
        let paths = crate::paths::CorePaths {
            config: self.config(),
            state: self.state(),
            verified: None,
            trial: None,
            privacy: Some(self.clone()),
            lifecycle: None,
        };
        let snapshot = crate::services::json(&paths, "/api/v3/snapshot").await?;
        if snapshot["core"]["pid"].as_u64() != Some(u64::from(ready.pid))
            || snapshot["core"]["test"].as_bool() != Some(true)
            || snapshot["core"]["started_at"]
                .as_u64()
                .is_none_or(|v| v == 0)
            || snapshot["server_epoch"].as_str().is_none_or(str::is_empty)
            || snapshot["settings"]["config_path"].as_str() != self.config().to_str()
        {
            return Err(invalid());
        }
        *self.proof.lock().map_err(|_| invalid())? = Some((
            u64::from(ready.pid),
            snapshot["core"]["started_at"]
                .as_u64()
                .ok_or_else(invalid)?,
            snapshot["server_epoch"]
                .as_str()
                .ok_or_else(invalid)?
                .into(),
        ));
        Ok(())
    }
    pub fn snapshot(&self, value: &serde_json::Value) -> Result<(), Code> {
        self.check()?;
        let proof = self.proof.lock().map_err(|_| invalid())?;
        let (pid, started, epoch) = proof.as_ref().ok_or_else(invalid)?;
        if value["core"]["pid"].as_u64() != Some(*pid)
            || value["core"]["started_at"].as_u64() != Some(*started)
            || value["server_epoch"].as_str() != Some(epoch)
            || value["settings"]["config_path"].as_str() != self.config().to_str()
        {
            return Err(invalid());
        }
        Ok(())
    }
}
#[cfg(target_os = "macos")]
fn sha256(bytes: &[u8]) -> Result<String, Code> {
    #[link(name = "System")]
    unsafe extern "C" {
        fn CC_SHA256(data: *const u8, len: u32, out: *mut u8) -> *mut u8;
    }
    let len = u32::try_from(bytes.len()).map_err(|_| invalid())?;
    let mut out = [0u8; 32];
    unsafe {
        CC_SHA256(bytes.as_ptr(), len, out.as_mut_ptr());
    }
    Ok(out.iter().map(|b| format!("{b:02x}")).collect())
}
#[cfg(not(target_os = "macos"))]
fn sha256(_: &[u8]) -> Result<String, Code> {
    Err(invalid())
}

#[derive(Clone, Copy, Debug, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
enum DiagnosticStage {
    Bootstrap,
    Initialization,
    Document,
    WaitingConnection,
    Mounted,
    Reload,
    Saved,
    Preview,
    Ordinary,
    Stream,
    Tools,
    Observed,
    Cleared,
    Cancelled,
    Unloaded,
    Cleanup,
    Finish,
}
#[derive(Clone, Copy, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
enum DiagnosticStatus {
    Http,
    Observed,
    Started,
    Completed,
    Failed,
}
#[derive(Debug, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
struct ReloadFlags {
    reload_returned: bool,
    current_identity: bool,
    controller_available: bool,
    document_available: Option<bool>,
    has_draft: bool,
    unsupported: bool,
    model_supported: Option<bool>,
    model_installed: Option<bool>,
}
#[derive(Clone, Copy, Debug, Serialize)]
#[serde(rename_all = "snake_case")]
enum DataHttpCode {
    SessionRequired,
    SessionInvalid,
    SessionHeaderConflict,
    LinkNotFound,
    PrivacyConfigurationUnavailable,
    PrivacyBlocked,
    Unauthorized,
    UnsupportedFeature,
    Other,
}
fn data_http_code(raw: &[u8]) -> DataHttpCode {
    let value: serde_json::Value = serde_json::from_slice(raw).unwrap_or(serde_json::Value::Null);
    match value["error"]["code"].as_str() {
        Some("session_required") => DataHttpCode::SessionRequired,
        Some("session_invalid") => DataHttpCode::SessionInvalid,
        Some("session_header_conflict") => DataHttpCode::SessionHeaderConflict,
        Some("link_not_found") => DataHttpCode::LinkNotFound,
        Some("privacy_configuration_unavailable") => DataHttpCode::PrivacyConfigurationUnavailable,
        Some("privacy_blocked") => DataHttpCode::PrivacyBlocked,
        Some("unauthorized") => DataHttpCode::Unauthorized,
        Some("unsupported_feature") => DataHttpCode::UnsupportedFeature,
        _ => DataHttpCode::Other,
    }
}
#[derive(Default)]
struct RequestObservation {
    status: std::sync::atomic::AtomicU16,
    http_code: Mutex<Option<DataHttpCode>>,
}
#[derive(Serialize)]
struct RequestDiagnostic {
    http_status: Option<u16>,
    error_code: Code,
    response_code: Option<DataHttpCode>,
}
impl Guard {
    // Debug diagnostics never advance sequence/join facts or publish a terminal
    // acceptance receipt. The closed enums exclude raw errors and payloads.
    fn diagnostic(
        &self,
        stage: DiagnosticStage,
        status: DiagnosticStatus,
        document: u64,
    ) -> Result<(), Code> {
        self.write_diagnostic(stage, status, document, None, None)
    }
    fn write_diagnostic(
        &self,
        stage: DiagnosticStage,
        status: DiagnosticStatus,
        document: u64,
        reload: Option<ReloadFlags>,
        request: Option<RequestDiagnostic>,
    ) -> Result<(), Code> {
        self.check()?;
        let stage_name = serde_json::to_value(stage).map_err(|_| invalid())?;
        let status_name = serde_json::to_value(status).map_err(|_| invalid())?;
        let name = CString::new(format!(
            "native-diagnostic-{}-{}.json",
            stage_name.as_str().ok_or_else(invalid)?,
            status_name.as_str().ok_or_else(invalid)?
        ))
        .map_err(|_| invalid())?;
        let root = self.open(&self.root, true).map_err(|_| invalid())?;
        let fd = unsafe {
            libc::openat(
                root.as_raw_fd(),
                name.as_ptr(),
                libc::O_WRONLY | libc::O_CREAT | libc::O_EXCL | libc::O_NOFOLLOW | libc::O_CLOEXEC,
                0o600,
            )
        };
        if fd < 0 {
            return Err(invalid());
        }
        let mut file = unsafe { fs::File::from_raw_fd(fd) };
        let m = &self.manifest;
        let raw=serde_json::to_vec(&serde_json::json!({"authority":"diagnostic_only","nonce":m.nonce,"document":document,"source_sha256":m.source_sha256,"host_sha256":m.host_sha256,"gui_sha256":m.gui_sha256,"artifact_sha256":m.artifact_sha256,"stage":stage,"status":status,"reload":reload,"request":request})).map_err(|_|invalid())?;
        file.write_all(&raw).map_err(|_| Code::Io)?;
        file.sync_all().map_err(|_| Code::Io)?;
        self.check()?;
        Ok(())
    }
}
#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct Observation {
    nonce: String,
    document: u64,
    step: String,
    ok: bool,
}
struct Sequence {
    nonce: String,
    next: usize,
}
impl Sequence {
    fn new(nonce: String) -> Self {
        Self { nonce, next: 0 }
    }
    fn accept(&mut self, observation: Observation) -> Result<(), Code> {
        if observation.nonce != self.nonce
            || observation.document != 1
            || !observation.ok
            || STEPS.get(self.next).copied() != Some(observation.step.as_str())
        {
            return Err(invalid());
        }
        self.next += 1;
        Ok(())
    }
}

pub struct Probe {
    guard: Guard,
    sequence: Mutex<Sequence>,
    data: Mutex<std::collections::BTreeMap<String, u32>>,
    // Admission/receipt commits and document revocation share one synchronous
    // lock. Never retain its guard across a transport await.
    document: Mutex<u64>,
}
fn complete_facts(rust: &std::collections::BTreeMap<String, u32>) -> Result<(), Code> {
    for required in [
        "save_completed_joined",
        "preview_completed_joined",
        "records_completed_joined",
        "clear_completed_joined",
        "model_cancel_completed_joined",
        "model_remove_completed_joined",
        "events_cancelled_joined",
        "ordinary_completed_joined",
        "stream_completed_joined",
        "tools_completed_joined",
        "data_cancelled_joined",
    ] {
        if rust.get(required).copied().unwrap_or(0) == 0 {
            return Err(invalid());
        }
    }
    Ok(())
}
pub fn prepare(app: &tauri::App, guard: Guard) -> Result<(), &'static str> {
    guard
        .diagnostic(DiagnosticStage::Bootstrap, DiagnosticStatus::Started, 0)
        .map_err(|_| "privacy_trial_diagnostic")?;
    if tauri::async_runtime::block_on(guard.authenticate()).is_err() {
        let _ = guard.diagnostic(DiagnosticStage::Bootstrap, DiagnosticStatus::Failed, 0);
        return Err("privacy_trial_authentication");
    }
    guard
        .diagnostic(DiagnosticStage::Bootstrap, DiagnosticStatus::Completed, 0)
        .map_err(|_| "privacy_trial_diagnostic")?;
    let nonce = guard.manifest.nonce.clone();
    app.manage(Probe {
        guard,
        sequence: Mutex::new(Sequence::new(nonce)),
        data: Mutex::new(std::collections::BTreeMap::new()),
        document: Mutex::new(0),
    });
    app.add_capability(r#"{"identifier":"privacy-native-active","windows":["main"],"permissions":["privacy-native-probe"]}"#).map_err(|_|"privacy_trial_capability")?;
    Ok(())
}
pub fn permit(app: &tauri::AppHandle, command: &str) -> bool {
    let Some(probe) = app.try_state::<Probe>() else {
        return true;
    };
    probe.document.lock().is_ok_and(|document| *document == 1)
        && probe.guard.check().is_ok()
        && [
            "privacy_probe",
            "control_open",
            "control_cancel",
            "settings_get",
            "settings_inspect",
        ]
        .contains(&command)
}
pub fn document_started(app: &tauri::AppHandle, url: &tauri::Url) {
    let Some(probe) = app.try_state::<Probe>() else {
        return;
    };
    probe.document_started(url);
}
impl Probe {
    fn document_started(&self, url: &tauri::Url) {
        let Ok(mut document) = self.document.lock() else {
            return;
        };
        if url.as_str() == "about:blank" && *document == 0 {
            return;
        }
        // Exactly one native app document is admitted per exclusive run. Reload or
        // foreign navigation permanently revokes this invocation, including queued
        // IPC from the old document; a fresh run/nonce is required.
        if url.scheme() == "tauri" || url.host_str() == Some("tauri.localhost") {
            *document = document.saturating_add(1);
        } else {
            *document = u64::MAX;
        }
        let status = if *document == 1 {
            DiagnosticStatus::Completed
        } else {
            DiagnosticStatus::Failed
        };
        let _ = self
            .guard
            .diagnostic(DiagnosticStage::Document, status, *document);
    }
}
pub fn initialization(guard: &Guard) -> Result<String, &'static str> {
    guard.check().map_err(|_| "privacy_trial_invalid")?;
    guard
        .diagnostic(
            DiagnosticStage::Initialization,
            DiagnosticStatus::Completed,
            0,
        )
        .map_err(|_| "privacy_trial_diagnostic")?;
    Ok(format!("Object.defineProperty(window,'__privacyTrial',{{value:Object.freeze({{nonce:'{}',document:1}})}});",guard.manifest.nonce))
}
#[derive(Deserialize)]
#[serde(tag = "kind", rename_all = "snake_case", deny_unknown_fields)]
enum Action {
    ReloadState {
        nonce: String,
        document: u64,
        flags: ReloadFlags,
    },
    Diagnostic {
        nonce: String,
        document: u64,
        stage: DiagnosticStage,
        status: DiagnosticStatus,
    },
    Observe {
        observation: Observation,
    },
    Request {
        nonce: String,
        document: u64,
        mode: RequestMode,
    },
    Finish {
        nonce: String,
        document: u64,
    },
}
#[derive(Debug, Deserialize, Clone, Copy)]
#[serde(rename_all = "snake_case")]
enum RequestMode {
    Ordinary,
    Stream,
    Tools,
    Cancel,
}
impl Probe {
    fn diagnostic(
        &self,
        nonce: &str,
        document: u64,
        stage: DiagnosticStage,
        status: DiagnosticStatus,
    ) -> Result<bool, Code> {
        let _admission = self.admit(nonce, document)?;
        self.guard.diagnostic(stage, status, document)?;
        Ok(true)
    }
    async fn finish(
        &self,
        nonce: &str,
        document: u64,
        joined: impl std::future::Future<Output = Result<std::collections::BTreeMap<String, u32>, Code>>,
    ) -> Result<bool, Code> {
        {
            let _admission = self.admit(nonce, document)?;
            if self.sequence.lock().map_err(|_| Code::Io)?.next != STEPS.len() {
                return Err(invalid());
            }
        }
        let mut rust = joined.await?;
        // Revocation wins if it occurs while joins are pending. Otherwise this
        // guard linearizes the entire receipt + completion-marker commit before
        // any subsequent navigation, not merely a check before the write.
        let _admission = self.admit(nonce, document)?;
        rust.extend(self.data.lock().map_err(|_| Code::Io)?.clone());
        complete_facts(&rust)?;
        let m = &self.guard.manifest;
        self.write(&serde_json::json!({"authority":"mounted_vue_rust_debug","nonce":nonce,"document":1,"source_sha256":m.source_sha256,"host_sha256":m.host_sha256,"gui_sha256":m.gui_sha256,"artifact_sha256":m.artifact_sha256,"steps":STEPS,"rust":rust,"complete":true}))?;
        Ok(true)
    }
    fn admit(&self, nonce: &str, document: u64) -> Result<std::sync::MutexGuard<'_, u64>, Code> {
        let current = self.document.lock().map_err(|_| Code::Io)?;
        self.guard.check()?;
        if nonce != self.guard.manifest.nonce || document != 1 {
            return Err(invalid());
        }
        if *current != 1 {
            return Err(invalid());
        }
        Ok(current)
    }
    async fn request(&self, nonce: &str, document: u64, mode: RequestMode) -> Result<bool, Code> {
        let (step, name, mode_name, stage) = match mode {
            RequestMode::Ordinary => (
                3,
                "ordinary_completed_joined",
                "ordinary",
                DiagnosticStage::Ordinary,
            ),
            RequestMode::Stream => (
                4,
                "stream_completed_joined",
                "stream",
                DiagnosticStage::Stream,
            ),
            RequestMode::Tools => (5, "tools_completed_joined", "tools", DiagnosticStage::Tools),
            RequestMode::Cancel => (
                8,
                "data_cancelled_joined",
                "cancel",
                DiagnosticStage::Cancelled,
            ),
        };
        {
            let _admission = self.admit(nonce, document)?;
            if self.sequence.lock().map_err(|_| Code::Io)?.next != step {
                return Err(invalid());
            }
            let mut data = self.data.lock().map_err(|_| Code::Io)?;
            if data.contains_key(name) {
                return Err(invalid());
            }
            data.insert(name.into(), 0);
        }
        let http = crate::services::http()?;
        let raw = self
            .guard
            .read(&self.guard.state().join("data-token"), 43)
            .map_err(|_| invalid())?;
        if raw.len() != 43
            || !raw
                .iter()
                .all(|b| b.is_ascii_alphanumeric() || b"_-".contains(b))
        {
            return Err(invalid());
        }
        let mut auth = reqwest::header::HeaderValue::from_bytes(
            &[b"Bearer ".as_slice(), raw.as_slice()].concat(),
        )
        .map_err(|_| invalid())?;
        auth.set_sensitive(true);
        let stream = matches!(
            mode,
            RequestMode::Stream | RequestMode::Tools | RequestMode::Cancel
        );
        let body = serde_json::json!({"model":"native","n":1,"stream":stream,"messages":[{"role":"user","content":if matches!(mode,RequestMode::Cancel){"Cancel native@example.invalid"}else{"native@example.invalid"}}],"tools":if matches!(mode,RequestMode::Tools){serde_json::json!([{"type":"function","function":{"name":"native","parameters":{"type":"object","properties":{}}}}])}else{serde_json::json!([])}});
        let request = http
            .post(format!(
                "http://127.0.0.1:{}/v1/chat/completions",
                self.guard.manifest.data_port
            ))
            .header(reqwest::header::AUTHORIZATION, auth)
            .header(reqwest::header::CONTENT_TYPE, "application/json")
            .header(
                "x-router-session",
                format!("privacy-native-{}-{mode_name}", self.guard.manifest.nonce),
            )
            .body(serde_json::to_vec(&body).map_err(|_| invalid())?);
        // A separate owned task pins the response/read future until completion
        // or read-abort. The receipt is updated only AFTER the task is joined.
        let (cancel_tx, mut cancel_rx) = tokio::sync::oneshot::channel::<()>();
        let (head_tx, head_rx) = tokio::sync::oneshot::channel::<()>();
        let cancel = matches!(mode, RequestMode::Cancel);
        let observation = std::sync::Arc::new(RequestObservation::default());
        let observed = observation.clone();
        let mut task = tauri::async_runtime::spawn(async move {
            let mut response = request.send().await.map_err(|_| Code::ConnectFailed)?;
            observed.status.store(
                response.status().as_u16(),
                std::sync::atomic::Ordering::Relaxed,
            );
            if !response.status().is_success() {
                let mut body = Vec::new();
                while let Some(chunk) = response.chunk().await.map_err(|_| Code::Io)? {
                    if body.len() + chunk.len() > 65536 {
                        break;
                    }
                    body.extend_from_slice(&chunk);
                }
                *observed.http_code.lock().map_err(|_| Code::Io)? = Some(data_http_code(&body));
                return Err(Code::Io);
            }
            let mut bytes = Vec::new();
            if cancel {
                let first = response
                    .chunk()
                    .await
                    .map_err(|_| Code::Io)?
                    .ok_or(Code::Io)?;
                if first.len() > 1024 * 1024 {
                    return Err(Code::TooLarge);
                }
                let _ = head_tx.send(());
                // TCP chunks may split one event. Additional data before the
                // controller sends cancellation is valid; keep a bounded read
                // pending until cancellation actually wins, then join this task.
                let mut received = first.len();
                loop {
                    tokio::select! {
                        biased;
                        canceled = &mut cancel_rx => {
                            canceled.map_err(|_| Code::Io)?;
                            drop(response);
                            break Ok(true);
                        }
                        chunk = response.chunk() => {
                            let chunk = chunk.map_err(|_| Code::Io)?.ok_or(Code::Io)?;
                            received += chunk.len();
                            if received > 1024 * 1024 {
                                break Err(Code::TooLarge);
                            }
                        }
                    }
                }
            } else {
                while let Some(chunk) = response.chunk().await.map_err(|_| Code::Io)? {
                    if bytes.len() + chunk.len() > 1024 * 1024 {
                        return Err(Code::TooLarge);
                    }
                    bytes.extend_from_slice(&chunk)
                }
                let text = std::str::from_utf8(&bytes).map_err(|_| Code::Io)?;
                if !text.contains("native@example.invalid") || text.contains("{{") {
                    return Ok(false);
                }
                match mode {
                    RequestMode::Ordinary => {
                        let value: serde_json::Value =
                            serde_json::from_str(text).map_err(|_| Code::Io)?;
                        Ok(value["choices"][0]["message"]["content"].as_str()
                            == Some("native@example.invalid"))
                    }
                    RequestMode::Stream | RequestMode::Tools => {
                        if !text.contains("data: [DONE]") {
                            return Ok(false);
                        }
                        let mut tools = [false; 2];
                        let mut content = String::new();
                        for line in text
                            .lines()
                            .filter_map(|l| l.strip_prefix("data: "))
                            .filter(|l| *l != "[DONE]")
                        {
                            let value: serde_json::Value =
                                serde_json::from_str(line).map_err(|_| Code::Io)?;
                            let delta = &value["choices"][0]["delta"];
                            if let Some(s) = delta["content"].as_str() {
                                content.push_str(s)
                            }
                            if let Some(calls) = delta["tool_calls"].as_array() {
                                for call in calls {
                                    if let Some(index) = call["index"].as_u64().filter(|i| *i < 2) {
                                        tools[index as usize] |= call["function"]["arguments"]
                                            .as_str()
                                            .is_some_and(|s| s.contains("native@example.invalid"));
                                    }
                                }
                            }
                        }
                        Ok(content == "native@example.invalid"
                            && (!matches!(mode, RequestMode::Tools) || tools.iter().all(|v| *v)))
                    }
                    RequestMode::Cancel => Err(Code::Io),
                }
            }
        });
        if cancel {
            if tokio::time::timeout(std::time::Duration::from_secs(10), head_rx)
                .await
                .is_err()
            {
                task.abort();
                let _ = task.await;
                self.request_failure(nonce, document, stage, &observation, Code::Timeout)?;
                return Err(Code::Timeout);
            }
            let _ = cancel_tx.send(());
        }
        let result = match tokio::time::timeout(std::time::Duration::from_secs(30), &mut task).await
        {
            Ok(Ok(result)) => result,
            Ok(Err(_)) => Err(Code::Io),
            Err(_) => {
                task.abort();
                let _ = task.await;
                Err(Code::Timeout)
            }
        };
        if !matches!(result, Ok(true)) {
            self.request_failure(
                nonce,
                document,
                stage,
                &observation,
                result.as_ref().err().copied().unwrap_or(Code::Io),
            )?;
        }
        if !result? {
            return Err(Code::Io);
        }
        let _admission = self.admit(nonce, document)?;
        let mut data = self.data.lock().map_err(|_| Code::Io)?;
        data.insert(name.into(), 1);
        Ok(true)
    }
    fn request_failure(
        &self,
        nonce: &str,
        document: u64,
        stage: DiagnosticStage,
        observed: &RequestObservation,
        code: Code,
    ) -> Result<(), Code> {
        let _admission = self.admit(nonce, document)?;
        let status = observed.status.load(std::sync::atomic::Ordering::Relaxed);
        let value = RequestDiagnostic {
            http_status: if status == 0 { None } else { Some(status) },
            error_code: code,
            response_code: *observed.http_code.lock().map_err(|_| Code::Io)?,
        };
        self.guard
            .write_diagnostic(stage, DiagnosticStatus::Http, document, None, Some(value))
    }
    fn write(&self, receipt: &impl Serialize) -> Result<(), Code> {
        self.guard.check()?;
        let root = self
            .guard
            .open(&self.guard.root, true)
            .map_err(|_| invalid())?;
        let name = CString::new("native-probe.json").map_err(|_| invalid())?;
        let fd = unsafe {
            libc::openat(
                root.as_raw_fd(),
                name.as_ptr(),
                libc::O_WRONLY | libc::O_CREAT | libc::O_EXCL | libc::O_NOFOLLOW | libc::O_CLOEXEC,
                0o600,
            )
        };
        if fd < 0 {
            return Err(invalid());
        }
        let mut file = unsafe { fs::File::from_raw_fd(fd) };
        let raw = serde_json::to_vec(receipt).map_err(|_| invalid())?;
        if raw.len() > 16384 {
            return Err(invalid());
        }
        file.write_all(&raw).map_err(|_| Code::Io)?;
        file.sync_all().map_err(|_| Code::Io)?;
        self.guard.check()?;
        let name = CString::new("native-probe-complete").map_err(|_| invalid())?;
        let fd = unsafe {
            libc::openat(
                root.as_raw_fd(),
                name.as_ptr(),
                libc::O_WRONLY | libc::O_CREAT | libc::O_EXCL | libc::O_NOFOLLOW | libc::O_CLOEXEC,
                0o600,
            )
        };
        if fd < 0 {
            return Err(invalid());
        }
        drop(unsafe { fs::File::from_raw_fd(fd) });
        Ok(())
    }
}
#[tauri::command]
pub async fn privacy_probe(
    action: serde_json::Value,
    window: tauri::WebviewWindow,
    probe: tauri::State<'_, Probe>,
    client: tauri::State<'_, crate::control::ControlClient>,
) -> Result<bool, Code> {
    if window.label() != "main" {
        return Err(invalid());
    }
    match serde_json::from_value::<Action>(action).map_err(|_| invalid())? {
        Action::ReloadState {
            nonce,
            document,
            flags,
        } => {
            let _admission = probe.admit(&nonce, document)?;
            probe.guard.write_diagnostic(
                DiagnosticStage::Reload,
                DiagnosticStatus::Observed,
                document,
                Some(flags),
                None,
            )?;
            Ok(true)
        }
        Action::Diagnostic {
            nonce,
            document,
            stage,
            status,
        } => probe.diagnostic(&nonce, document, stage, status),
        Action::Observe { observation } => {
            let _admission = probe.admit(&observation.nonce, observation.document)?;
            probe
                .sequence
                .lock()
                .map_err(|_| Code::Io)?
                .accept(observation)?;
            Ok(true)
        }
        Action::Request {
            nonce,
            document,
            mode,
        } => probe.request(&nonce, document, mode).await,
        Action::Finish { nonce, document } => {
            probe.finish(&nonce, document, client.trial_join()).await
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::os::unix::fs::{symlink, PermissionsExt};
    #[test]
    fn diagnostic_action_has_closed_stages_and_no_raw_error_fields() {
        let value = serde_json::json!({"kind":"diagnostic","nonce":"a".repeat(32),"document":1,"stage":"preview","status":"failed"});
        assert!(serde_json::from_value::<Action>(value.clone()).is_ok());
        let reload = serde_json::json!({"kind":"reload_state","nonce":"a".repeat(32),"document":1,"flags":{"reload_returned":true,"current_identity":true,"controller_available":true,"document_available":true,"has_draft":true,"unsupported":false,"model_supported":true,"model_installed":false}});
        assert!(serde_json::from_value::<Action>(reload.clone()).is_ok());
        let mut bad = reload;
        bad["flags"]["raw_error"] = "SYNTHETIC_PRIVATE_SENTINEL".into();
        assert!(serde_json::from_value::<Action>(bad).is_err());
        let mut bad = value.clone();
        bad["stage"] = "SYNTHETIC_PRIVATE_SENTINEL".into();
        assert!(serde_json::from_value::<Action>(bad).is_err());
        let mut bad = value;
        bad["error"] = "SYNTHETIC_PRIVATE_SENTINEL".into();
        assert!(serde_json::from_value::<Action>(bad).is_err());
    }
    #[test]
    fn diagnostics_are_private_exclusive_and_never_acceptance_or_revoked() {
        let (_temp, guard) = fixture();
        let probe = Probe {
            guard,
            sequence: Mutex::new(Sequence::new("a".repeat(32))),
            data: Mutex::new(Default::default()),
            document: Mutex::new(1),
        };
        assert!(probe
            .diagnostic(
                &"a".repeat(32),
                1,
                DiagnosticStage::Preview,
                DiagnosticStatus::Failed
            )
            .is_ok());
        let path = probe
            .guard
            .root
            .join("native-diagnostic-preview-failed.json");
        let metadata = fs::symlink_metadata(&path).unwrap();
        assert!(private(&metadata, false));
        let value: serde_json::Value = serde_json::from_slice(&fs::read(&path).unwrap()).unwrap();
        assert_eq!(value["authority"], "diagnostic_only");
        assert_eq!(value["document"], 1);
        assert!(value.get("complete").is_none());
        assert!(value.get("rust").is_none());
        assert_eq!(probe.sequence.lock().unwrap().next, 0);
        assert!(probe.data.lock().unwrap().is_empty());
        assert!(probe
            .diagnostic(
                &"a".repeat(32),
                1,
                DiagnosticStage::Preview,
                DiagnosticStatus::Failed
            )
            .is_err());
        *probe.document.lock().unwrap() = 2;
        assert!(probe
            .diagnostic(
                &"a".repeat(32),
                1,
                DiagnosticStage::Saved,
                DiagnosticStatus::Failed
            )
            .is_err());
        assert!(!probe
            .guard
            .root
            .join("native-diagnostic-saved-failed.json")
            .exists());
        assert!(!probe.guard.root.join("native-probe.json").exists());
    }
    #[test]
    fn request_revocation_during_response_refuses_data_fact() {
        let (_temp, mut guard) = fixture();
        let listener = std::net::TcpListener::bind("127.0.0.1:0").unwrap();
        guard.manifest.data_port = listener.local_addr().unwrap().port();
        fs::write(guard.state().join("data-token"), "a".repeat(43)).unwrap();
        fs::set_permissions(
            guard.state().join("data-token"),
            fs::Permissions::from_mode(0o600),
        )
        .unwrap();
        let probe = std::sync::Arc::new(Probe {
            guard,
            sequence: Mutex::new(Sequence {
                nonce: "a".repeat(32),
                next: 3,
            }),
            data: Mutex::new(Default::default()),
            document: Mutex::new(1),
        });
        let (entered_tx, entered_rx) = std::sync::mpsc::channel();
        let (resume_tx, resume_rx) = std::sync::mpsc::channel();
        let server = std::thread::spawn(move || {
            let (mut stream, _) = listener.accept().unwrap();
            stream
                .set_read_timeout(Some(std::time::Duration::from_secs(3)))
                .unwrap();
            let mut buf = [0; 4096];
            assert!(stream.read(&mut buf).unwrap() > 0);
            entered_tx.send(()).unwrap();
            resume_rx
                .recv_timeout(std::time::Duration::from_secs(3))
                .unwrap();
            let raw = serde_json::to_vec(&serde_json::json!({"choices":[{"index":0,"message":{"content":"native@example.invalid"}}]})).unwrap();
            write!(
                stream,
                "HTTP/1.1 200 OK\r\nContent-Length: {}\r\nConnection: close\r\n\r\n",
                raw.len()
            )
            .unwrap();
            stream.write_all(&raw).unwrap();
        });
        let pending = probe.clone();
        let task = tauri::async_runtime::spawn(async move {
            pending
                .request(&"a".repeat(32), 1, RequestMode::Ordinary)
                .await
        });
        entered_rx
            .recv_timeout(std::time::Duration::from_secs(3))
            .unwrap();
        probe.document_started(&tauri::Url::parse("https://foreign.invalid").unwrap());
        resume_tx.send(()).unwrap();
        let result = tauri::async_runtime::block_on(task).unwrap();
        server.join().unwrap();
        assert!(result.is_err(), "revoked_request_accepted");
        assert!(
            probe.data.lock().unwrap().values().all(|v| *v == 0),
            "revoked_data_fact_admitted"
        );
    }
    #[test]
    fn finish_revocation_during_join_refuses_receipt_and_marker() {
        for revoke in [false, true] {
            let (_temp, guard) = fixture();
            let probe = std::sync::Arc::new(Probe {
                guard,
                sequence: Mutex::new(Sequence {
                    nonce: "a".repeat(32),
                    next: STEPS.len(),
                }),
                data: Mutex::new(Default::default()),
                document: Mutex::new(1),
            });
            let (entered_tx, entered_rx) = std::sync::mpsc::channel();
            let (resume_tx, resume_rx) = tokio::sync::oneshot::channel();
            let pending = probe.clone();
            let task = tauri::async_runtime::spawn(async move {
                pending
                    .finish(&"a".repeat(32), 1, async move {
                        entered_tx.send(()).unwrap();
                        resume_rx.await.unwrap();
                        Ok([
                            "save_completed_joined",
                            "preview_completed_joined",
                            "records_completed_joined",
                            "clear_completed_joined",
                            "model_cancel_completed_joined",
                            "model_remove_completed_joined",
                            "events_cancelled_joined",
                            "ordinary_completed_joined",
                            "stream_completed_joined",
                            "tools_completed_joined",
                            "data_cancelled_joined",
                        ]
                        .into_iter()
                        .map(|k| (k.into(), 1))
                        .collect())
                    })
                    .await
            });
            entered_rx
                .recv_timeout(std::time::Duration::from_secs(3))
                .unwrap();
            if revoke {
                probe.document_started(&tauri::Url::parse("tauri://localhost").unwrap());
            }
            resume_tx.send(()).unwrap();
            let result = tauri::async_runtime::block_on(task).unwrap();
            assert!(result.is_err() == revoke, "revoked_finish_accepted");
            assert!(
                probe.guard.root.join("native-probe.json").exists() != revoke,
                "revoked_receipt_written"
            );
            assert!(
                probe.guard.root.join("native-probe-complete").exists() != revoke,
                "revoked_marker_written"
            );
        }
    }
    fn fixture() -> (tempfile::TempDir, Guard) {
        let temp = tempfile::tempdir().unwrap();
        let root = fs::canonicalize(temp.path()).unwrap();
        fs::set_permissions(&root, fs::Permissions::from_mode(0o700)).unwrap();
        for dir in [
            "home",
            "config",
            "container",
            "bin",
            "logs",
            "webview",
            "artifacts",
            "home/Library/Application Support/local.modelrouter.gui.privacy-native",
            "container/application/state/privacy",
        ] {
            let path = root.join(dir);
            fs::create_dir_all(&path).unwrap();
            for parent in path.ancestors().take_while(|p| p.starts_with(&root)) {
                fs::set_permissions(parent, fs::Permissions::from_mode(0o700)).unwrap();
            }
        }
        let info = fs::symlink_metadata(&root).unwrap();
        let raw=serde_json::to_vec(&serde_json::json!({"version":1,"nonce":"a".repeat(32),"device":info.dev(),"inode":info.ino(),"source_sha256":"a".repeat(64),"host_sha256":"a".repeat(64),"gui_sha256":"a".repeat(64),"artifact_sha256":"a".repeat(64),"config":"config/core.toml","state":"container/application/state","data_port":21001,"control_port":21002,"upstream_port":21003,"parent_pid":2,"command":"init-serve"})).unwrap();
        fs::write(root.join("native-manifest.json"), &raw).unwrap();
        fs::set_permissions(
            root.join("native-manifest.json"),
            fs::Permissions::from_mode(0o600),
        )
        .unwrap();
        let guard = Guard {
            root: root.clone(),
            manifest: serde_json::from_slice(&raw).unwrap(),
            identity: identity(&info),
            manifest_bytes: raw,
            pins: vec![(
                root.join("config"),
                identity(&fs::metadata(root.join("config")).unwrap()),
            )],
            files: Vec::new(),
            proof: Default::default(),
        };
        fs::write(guard.config(),"schema_version = 4\n[server]\ndata_addr = \"127.0.0.1:21001\"\ncontrol_addr = \"127.0.0.1:21002\"\n").unwrap();
        fs::set_permissions(guard.config(), fs::Permissions::from_mode(0o600)).unwrap();
        (temp, guard)
    }
    #[test]
    fn private_reads_reject_escape_links_and_substitution() {
        let (_temp, guard) = fixture();
        assert!(guard.check().is_ok());
        assert!(guard.read(&guard.config(), 1024).is_ok());
        assert!(guard.read(Path::new("/etc/hosts"), 1024).is_err());
        let link = guard.root.join("config/link");
        symlink(guard.config(), &link).unwrap();
        assert!(guard.read(&link, 1024).is_err());
        fs::remove_file(&link).unwrap();
        fs::hard_link(guard.config(), &link).unwrap();
        assert!(guard.read(&guard.config(), 1024).is_err());
        fs::remove_file(&link).unwrap();
        fs::rename(guard.root.join("config"), guard.root.join("config-old")).unwrap();
        fs::create_dir(guard.root.join("config")).unwrap();
        fs::set_permissions(guard.root.join("config"), fs::Permissions::from_mode(0o700)).unwrap();
        assert!(guard.check().is_err());
    }
    #[test]
    fn settings_never_admit_router_start_or_external_state() {
        let (_temp, guard) = fixture();
        let settings = Settings {
            router_source: crate::settings::RouterSource::Custom,
            router_path: String::new(),
            config_path: guard.config().to_str().map(str::to_owned),
            state_dir: guard.state().to_str().map(str::to_owned),
            auto_start_core: false,
        };
        assert!(guard.settings(&settings).is_ok());
        assert!(guard
            .settings(&Settings {
                auto_start_core: true,
                ..settings.clone()
            })
            .is_err());
        assert!(guard
            .settings(&Settings {
                router_path: "/outside".into(),
                ..settings.clone()
            })
            .is_err());
        assert!(guard
            .settings(&Settings {
                state_dir: Some("/outside".into()),
                ..settings
            })
            .is_err());
        assert!(guard
            .location(&guard.home(), &guard.app_config().join("gui-settings.json"))
            .is_ok());
        assert!(guard
            .location(
                Path::new("/outside"),
                Path::new("/outside/gui-settings.json")
            )
            .is_err());
    }
    #[test]
    fn identity_and_completion_are_not_availability_or_command_invocation() {
        let (_temp, guard) = fixture();
        let value = serde_json::json!({"core":{"pid":2,"started_at":3},"server_epoch":"epoch","settings":{"config_path":guard.config()}});
        assert!(guard.snapshot(&value).is_err());
        *guard.proof.lock().unwrap() = Some((2, 3, "epoch".into()));
        assert!(guard.snapshot(&value).is_ok());
        let mut wrong = value;
        wrong["server_epoch"] = serde_json::json!("foreign");
        assert!(guard.snapshot(&wrong).is_err());
        assert!(complete_facts(&Default::default()).is_err());
        let mut config = tauri::utils::config::Config::default();
        assert!(trial_window(&config).is_err());
        config.identifier = IDENTIFIER.into();
        config.app.windows = vec![tauri::utils::config::WindowConfig::default()];
        assert!(trial_window(&config).is_err());
        config.app.windows[0].create = false;
        assert!(trial_window(&config).is_ok());
    }
    #[test]
    #[cfg(target_os = "macos")]
    fn digest_is_full_sha256() {
        assert_eq!(
            sha256(b"abc").unwrap(),
            "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad"
        );
    }
    #[test]
    fn native_control_evidence_waits_for_response_or_abort_and_task_join() {
        struct Idle;
        impl crate::settings::CoreOwnership for Idle {
            fn with_running(
                &self,
                f: &mut dyn FnMut(bool) -> Result<(), crate::manager::ManagerError>,
            ) -> Result<(), crate::manager::ManagerError> {
                f(false)
            }
        }
        for cancel in [false, true] {
            let (_temp, mut guard) = fixture();
            let listener = std::net::TcpListener::bind("127.0.0.1:0").unwrap();
            let port = listener.local_addr().unwrap().port();
            guard.manifest.control_port = port;
            let mut raw: serde_json::Value = serde_json::from_slice(&guard.manifest_bytes).unwrap();
            raw["control_port"] = serde_json::json!(port);
            guard.manifest_bytes = serde_json::to_vec(&raw).unwrap();
            fs::write(
                guard.root.join("native-manifest.json"),
                &guard.manifest_bytes,
            )
            .unwrap();
            fs::write(guard.config(),format!("schema_version = 4\n[server]\ndata_addr = \"127.0.0.1:21001\"\ncontrol_addr = \"127.0.0.1:{port}\"\n")).unwrap();
            let settings = Settings {
                router_source: crate::settings::RouterSource::Custom,
                router_path: String::new(),
                config_path: guard.config().to_str().map(str::to_owned),
                state_dir: guard.state().to_str().map(str::to_owned),
                auto_start_core: false,
            };
            let settings_path = guard.app_config().join("gui-settings.json");
            fs::write(&settings_path, serde_json::to_vec(&settings).unwrap()).unwrap();
            fs::set_permissions(&settings_path, fs::Permissions::from_mode(0o600)).unwrap();
            fs::write(guard.state().join("control-token"), "a".repeat(43)).unwrap();
            fs::set_permissions(
                guard.state().join("control-token"),
                fs::Permissions::from_mode(0o600),
            )
            .unwrap();
            let store = std::sync::Arc::new(
                crate::settings::SettingsStore::new(
                    guard.home(),
                    guard.app_config(),
                    std::sync::Arc::new(Idle),
                )
                .with_privacy(Some(guard)),
            );
            let client = crate::control::ControlClient::new(store).unwrap();
            assert!(client
                .open(
                    crate::control::Route::PrivacyModel {
                        operation: crate::control::ModelOperation::Download,
                        model_id: None,
                        base_revision: None,
                    },
                    tauri::ipc::Channel::new(|_| Ok(()))
                )
                .is_err());
            let (closed_tx, closed_rx) = std::sync::mpsc::channel();
            let server = std::thread::spawn(move || {
                let (mut stream, _) = listener.accept().unwrap();
                stream
                    .set_read_timeout(Some(std::time::Duration::from_secs(3)))
                    .unwrap();
                let mut bytes = [0; 4096];
                let _ = stream.read(&mut bytes).unwrap();
                if cancel {
                    stream.write_all(b"HTTP/1.1 200 OK\r\nContent-Type: text/event-stream\r\nConnection: close\r\n\r\ndata: {}\n\n").unwrap();
                    let read = stream.read(&mut bytes);
                    closed_tx.send(matches!(read, Ok(0))).unwrap();
                } else {
                    stream
                        .write_all(
                            b"HTTP/1.1 200 OK\r\nContent-Length: 2\r\nConnection: close\r\n\r\n{}",
                        )
                        .unwrap();
                    closed_tx.send(true).unwrap();
                }
            });
            let (events_tx, events_rx) = std::sync::mpsc::channel();
            let channel = tauri::ipc::Channel::new(move |body| {
                events_tx
                    .send(body.deserialize::<crate::control::ControlEvent>().unwrap())
                    .unwrap();
                Ok(())
            });
            let id = client
                .open(
                    if cancel {
                        crate::control::Route::Events {}
                    } else {
                        crate::control::Route::PrivacyGet {}
                    },
                    channel,
                )
                .unwrap();
            loop {
                let event = events_rx
                    .recv_timeout(std::time::Duration::from_secs(3))
                    .unwrap();
                if matches!(event, crate::control::ControlEvent::End)
                    || cancel && matches!(event, crate::control::ControlEvent::Head { .. })
                {
                    break;
                }
            }
            if cancel {
                client.cancel(&id).unwrap();
            }
            let facts = tauri::async_runtime::block_on(client.trial_join()).unwrap();
            assert_eq!(
                facts.get(if cancel {
                    "events_cancelled_joined"
                } else {
                    "get_completed_joined"
                }),
                Some(&1)
            );
            assert!(closed_rx
                .recv_timeout(std::time::Duration::from_secs(3))
                .unwrap());
            server.join().unwrap();
            assert!(client
                .open(
                    crate::control::Route::PrivacyGet {},
                    tauri::ipc::Channel::new(|_| Ok(()))
                )
                .is_err());
        }
    }
    #[test]
    fn data_http_failure_is_safe_and_never_completed() {
        let (_temp, mut guard) = fixture();
        let listener = std::net::TcpListener::bind("127.0.0.1:0").unwrap();
        guard.manifest.data_port = listener.local_addr().unwrap().port();
        fs::write(guard.state().join("data-token"), "a".repeat(43)).unwrap();
        fs::set_permissions(
            guard.state().join("data-token"),
            fs::Permissions::from_mode(0o600),
        )
        .unwrap();
        let server = std::thread::spawn(move || {
            let (mut stream, _) = listener.accept().unwrap();
            let mut b = [0; 4096];
            stream.read(&mut b).unwrap();
            let raw =
                br#"{"error":{"code":"session_required","message":"SYNTHETIC_PRIVATE_SENTINEL"}}"#;
            write!(
                stream,
                "HTTP/1.1 400 Bad Request\r\nContent-Length: {}\r\nConnection: close\r\n\r\n",
                raw.len()
            )
            .unwrap();
            stream.write_all(raw).unwrap();
        });
        let probe = Probe {
            guard,
            sequence: Mutex::new(Sequence {
                nonce: "a".repeat(32),
                next: 3,
            }),
            data: Mutex::new(Default::default()),
            document: Mutex::new(1),
        };
        assert!(tauri::async_runtime::block_on(probe.request(
            &"a".repeat(32),
            1,
            RequestMode::Ordinary
        ))
        .is_err());
        server.join().unwrap();
        let path = probe
            .guard
            .root
            .join("native-diagnostic-ordinary-http.json");
        assert!(path.is_file());
        let raw = fs::read(&path).unwrap();
        assert!(!String::from_utf8_lossy(&raw).contains("SYNTHETIC_PRIVATE_SENTINEL"));
        let value: serde_json::Value = serde_json::from_slice(&raw).unwrap();
        assert_eq!(value["request"]["http_status"], 400);
        assert_eq!(value["request"]["response_code"], "session_required");
        assert_eq!(value["authority"], "diagnostic_only");
        assert!(probe.data.lock().unwrap().values().all(|v| *v == 0));
        assert!(!probe.guard.root.join("native-probe.json").exists());
    }
    #[test]
    fn data_probe_checks_real_bounded_http_completion_tools_and_read_abort() {
        for mode in [
            RequestMode::Ordinary,
            RequestMode::Stream,
            RequestMode::Tools,
            RequestMode::Cancel,
        ] {
            let (_temp, mut guard) = fixture();
            let listener = std::net::TcpListener::bind("127.0.0.1:0").unwrap();
            guard.manifest.data_port = listener.local_addr().unwrap().port();
            let clone = listener.try_clone().unwrap();
            fs::write(guard.state().join("data-token"), "a".repeat(43)).unwrap();
            fs::set_permissions(
                guard.state().join("data-token"),
                fs::Permissions::from_mode(0o600),
            )
            .unwrap();
            let server = std::thread::spawn(move || {
                let (mut stream, _) = clone.accept().unwrap();
                stream
                    .set_read_timeout(Some(std::time::Duration::from_secs(3)))
                    .unwrap();
                let mut request = Vec::new();
                let mut buf = [0; 4096];
                loop {
                    let n = stream.read(&mut buf).unwrap();
                    assert!(n > 0);
                    request.extend_from_slice(&buf[..n]);
                    if let Some(header) = request.windows(4).position(|w| w == b"\r\n\r\n") {
                        let headers = std::str::from_utf8(&request[..header]).unwrap();
                        let length = headers
                            .lines()
                            .find_map(|l| {
                                l.to_ascii_lowercase()
                                    .strip_prefix("content-length: ")
                                    .and_then(|n| n.parse::<usize>().ok())
                            })
                            .unwrap();
                        if request.len() >= header + 4 + length {
                            break;
                        }
                    }
                    assert!(request.len() < 65536);
                }
                let headers = std::str::from_utf8(
                    &request[..request.windows(4).position(|w| w == b"\r\n\r\n").unwrap()],
                )
                .unwrap()
                .to_ascii_lowercase();
                let mode_name = match mode {
                    RequestMode::Ordinary => "ordinary",
                    RequestMode::Stream => "stream",
                    RequestMode::Tools => "tools",
                    RequestMode::Cancel => "cancel",
                };
                let expected = format!(
                    "x-router-session: privacy-native-{}-{mode_name}",
                    "a".repeat(32)
                );
                if !headers.lines().any(|line| line == expected) {
                    let raw = br#"{"error":{"code":"session_required"}}"#;
                    write!(stream,"HTTP/1.1 400 Bad Request\r\nContent-Length: {}\r\nConnection: close\r\n\r\n",raw.len()).unwrap();
                    stream.write_all(raw).unwrap();
                    return false;
                }
                if matches!(mode, RequestMode::Ordinary) {
                    let raw=serde_json::to_vec(&serde_json::json!({"choices":[{"index":0,"message":{"content":"native@example.invalid"}}]})).unwrap();
                    write!(
                        stream,
                        "HTTP/1.1 200 OK\r\nContent-Length: {}\r\nConnection: close\r\n\r\n",
                        raw.len()
                    )
                    .unwrap();
                    stream.write_all(&raw).unwrap();
                    return true;
                }
                stream.write_all(b"HTTP/1.1 200 OK\r\nContent-Type: text/event-stream\r\nConnection: close\r\n\r\n").unwrap();
                let delta = if matches!(mode, RequestMode::Tools) {
                    serde_json::json!({"content":"native@example.invalid","tool_calls":[{"index":0,"function":{"arguments":"native@example.invalid"}},{"index":1,"function":{"arguments":"native@example.invalid"}}]})
                } else {
                    serde_json::json!({"content":"native@example.invalid"})
                };
                let sent = writeln!(
                    stream,
                    "data: {}\n",
                    serde_json::json!({"choices":[{"index":0,"delta":delta}]})
                )
                .and_then(|_| stream.flush());
                if let Err(error) = sent {
                    return matches!(mode, RequestMode::Cancel)
                        && matches!(
                            error.kind(),
                            std::io::ErrorKind::ConnectionReset | std::io::ErrorKind::BrokenPipe
                        );
                }
                if matches!(mode, RequestMode::Cancel) {
                    return match stream.read(&mut buf) {
                        Ok(0) => true,
                        Err(error) => matches!(
                            error.kind(),
                            std::io::ErrorKind::ConnectionReset | std::io::ErrorKind::BrokenPipe
                        ),
                        _ => false,
                    };
                }
                stream.write_all(b"data: [DONE]\n\n").unwrap();
                true
            });
            let next = match mode {
                RequestMode::Ordinary => 3,
                RequestMode::Stream => 4,
                RequestMode::Tools => 5,
                RequestMode::Cancel => 8,
            };
            let probe = Probe {
                guard,
                sequence: Mutex::new(Sequence {
                    nonce: "a".repeat(32),
                    next,
                }),
                data: Mutex::new(Default::default()),
                document: Mutex::new(1),
            };
            let result = tauri::async_runtime::block_on(probe.request(&"a".repeat(32), 1, mode));
            assert!(result.is_ok_and(|v| v), "mode={mode:?} result={result:?}");
            assert!(server.join().unwrap());
            assert!(
                tauri::async_runtime::block_on(probe.request(&"a".repeat(32), 1, mode)).is_err()
            );
            listener.set_nonblocking(true).unwrap();
            assert!(matches!(listener.accept(),Err(e) if e.kind()==std::io::ErrorKind::WouldBlock));
            assert!(probe.data.lock().unwrap().values().all(|v| *v == 1));
        }
    }
    #[test]
    fn activation_is_explicit_and_competing_flags_fail_closed() {
        assert!(activation(None, None, false).is_ok_and(|v| !v));
        assert!(activation(Some("relative"), None, false).is_err());
        assert!(activation(None, Some("a"), false).is_err());
        assert!(activation(
            Some("/owned"),
            Some("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"),
            true
        )
        .is_err());
    }
    #[test]
    fn stale_readiness_never_contacts_listener_and_wrong_token_never_authenticates() {
        for stale in [true, false] {
            let (_temp, mut guard) = fixture();
            let listener = std::net::TcpListener::bind("127.0.0.1:0").unwrap();
            guard.manifest.control_port = listener.local_addr().unwrap().port();
            let mut raw: serde_json::Value = serde_json::from_slice(&guard.manifest_bytes).unwrap();
            raw["control_port"] = serde_json::json!(guard.manifest.control_port);
            guard.manifest_bytes = serde_json::to_vec(&raw).unwrap();
            fs::write(
                guard.root.join("native-manifest.json"),
                &guard.manifest_bytes,
            )
            .unwrap();
            for (name, value) in [
                (
                    "native-ready.json",
                    serde_json::json!({"nonce":if stale{"b".repeat(32)}else{"a".repeat(32)},"source_sha256":"a".repeat(64),"host_sha256":"a".repeat(64),"pid":std::process::id()}),
                ),
                (
                    "native-child.json",
                    serde_json::json!({"nonce":if stale{"b".repeat(32)}else{"a".repeat(32)},"pid":std::process::id()}),
                ),
            ] {
                let path = guard.root.join(name);
                fs::write(&path, serde_json::to_vec(&value).unwrap()).unwrap();
                fs::set_permissions(path, fs::Permissions::from_mode(0o600)).unwrap();
            }
            for path in [
                guard.root.join("native-ready-complete"),
                guard.state().join("control-token"),
            ] {
                fs::write(
                    &path,
                    if path.ends_with("control-token") {
                        "a".repeat(43)
                    } else {
                        String::new()
                    },
                )
                .unwrap();
                fs::set_permissions(path, fs::Permissions::from_mode(0o600)).unwrap();
            }
            if stale {
                listener.set_nonblocking(true).unwrap();
                assert!(tauri::async_runtime::block_on(guard.authenticate()).is_err());
                assert!(
                    matches!(listener.accept(),Err(e) if e.kind()==std::io::ErrorKind::WouldBlock)
                );
            } else {
                let server = std::thread::spawn(move || {
                    let (mut stream, _) = listener.accept().unwrap();
                    stream
                        .set_read_timeout(Some(std::time::Duration::from_secs(3)))
                        .unwrap();
                    let mut bytes = [0; 4096];
                    let _ = stream.read(&mut bytes).unwrap();
                    stream.write_all(b"HTTP/1.1 401 Unauthorized\r\nContent-Length: 0\r\nConnection: close\r\n\r\n").unwrap();
                });
                assert!(tauri::async_runtime::block_on(guard.authenticate()).is_err());
                assert!(guard.proof.lock().unwrap().is_none());
                server.join().unwrap();
            }
        }
    }
    #[test]
    fn closed_step_payload_and_document_binding() {
        let nonce = "a".repeat(32);
        let mut sequence = Sequence::new(nonce.clone());
        let valid = serde_json::json!({"nonce":nonce,"document":1,"step":"mounted","ok":true});
        assert!(sequence
            .accept(serde_json::from_value(valid.clone()).unwrap())
            .is_ok());
        assert!(sequence
            .accept(serde_json::from_value(valid.clone()).unwrap())
            .is_err());
        let mut bad = valid.clone();
        bad["original"] = serde_json::json!(true);
        assert!(serde_json::from_value::<Observation>(bad).is_err());
        let mut bad = valid.clone();
        bad["nonce"] = serde_json::json!("b".repeat(32));
        assert!(Sequence::new(nonce.clone())
            .accept(serde_json::from_value(bad).unwrap())
            .is_err());
        let mut bad = valid;
        bad["document"] = serde_json::json!(2);
        assert!(Sequence::new(nonce)
            .accept(serde_json::from_value(bad).unwrap())
            .is_err());
    }
}
