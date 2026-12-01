//! Managed OpenCode entry: a separate provider/plugin pair plus the private
//! loopback RPC used for the two account actions. This module deliberately does
//! not reuse the old bare-hook strict experiment. It reuses the existing JSONC
//! field writer, private backup and undo journal for the configuration patch.
//!
//! Private boundary:
//! - The capability file lives under an app-private 0700 root derived by Rust.
//!   Its path and contents never cross the WebView boundary.
//! - The rendezvous file is written by the plugin, not by this process. It is
//!   only accepted when it is a regular 0600 file owned by this user, matches
//!   the approved scope/instance/location/pairing epoch, has not expired, and
//!   its PID/start identity owns the listening port.
//! - The RPC key is only in the private rendezvous file. It is not a Core
//!   capability or bearer and is never logged or returned.
//!
//! 0700/0600 protects against other users. A same-UID process can read and
//! rewrite these files; the HMAC and listener identity checks narrow the peer
//! to the expected process but cannot defend against a compromised same-UID
//! process.
//!
//! # Cross-language contract (B1)
//!
//! Per-scope private layout under the app-private `opencode-managed` root:
//! `<scope_id>/capability.json`, `binding.json`, `rendezvous.json`.
//! The capability file is written only by Native:
//! `{"version":1,"scope_id","instance_id","location","epoch","core_url",
//! "capability","expires_at"}`. The plugin uses `core_url` plus
//! `Authorization: Bearer <capability>` on the scoped Core routes; it never
//! sends the control token.
//!
//! The approved config patch sets root `model` to
//! `modelrouter-managed/modelresponses`, appends one `plugins` entry
//! `{"package":"file://.../opencode-managed-switch","options":
//! {"pairing_root","capability_file","scope_id","instance_id","location",
//! "epoch"}}`, and merges `providers.modelrouter-managed` with
//! `package` = `file://.../opencode-managed-switch/managed-provider.mjs`,
//! `settings` = `{"capabilityFile","pairingRoot","scope":{"scope_id",
//! "instance_id","location","epoch"},"include":[]}`,
//! `compatibility.supportsPromptCacheKey=false`, and
//! `models.modelresponses` name/context/output limits. Existing comments,
//! unrelated providers/plugins and an explicit legacy Chat provider are kept
//! byte-for-byte; the patch never auto-migrates or activates an existing file.
//! OpenCode 2.4.x only loads configured plugin *directories*, so the plugin
//! package is the resource directory URL; its `package.json` exports `index.mjs`.
//! An unpublished legacy entry pointing at `index.mjs` with the same options is
//! recognized instead of appended again.
//!
//! The plugin writes `rendezvous.json` atomically with mode 0600:
//! `{"version":1,"scope_id","instance_id","location","pairing_epoch",
//! "bridge_epoch","pid","process_start_sec","process_start_usec","expires_at",
//! "port","rpc_key"}`. `pairing_epoch` is the decimal Core scope epoch.
//! `rpc_key` is an independent 32-byte base64url secret, never the Core
//! capability/bearer. Native rejects a symlink, non-regular file, non-0600
//! mode, different owner, expired time, identity mismatch, or a PID/start
//! identity that does not own the listening port. A new pairing epoch or a
//! changed identity requires a new rendezvous/pairing.
//!
//! Native sends exactly two actions over fixed `POST
//! http://127.0.0.1:<port>/v1/modelrouter-managed/rpc`:
//! `{"version":1,"action":"listAccounts","payload":{}}` and
//! `{"version":1,"action":"identifyAccounts","payload":{"connection_refs":
//! [...]}}`. Headers are `content-type: application/json`,
//! `x-modelrouter-managed-version: 1`,
//! `x-modelrouter-managed-nonce: <22-char base64url>`, and
//! `x-modelrouter-managed-mac: <43-char base64url>`.
//!
//! MAC canonical bytes are, for each field in order,
//! `u32_be(utf8_len) || utf8_bytes`:
//! request: domain `modelrouter-managed-rpc-v1`, `request`, `POST`, rpc path,
//! `application/json`, scope_id, instance_id, location, pairing_epoch,
//! bridge_epoch, decimal port, nonce, action, lowercase body SHA-256 hex.
//! response: the same with `response` and a final decimal HTTP status.
//! `mac = base64url_no_pad(HMAC-SHA256(rpc_key_bytes, canonical))`. The plugin
//! must reject a reused request nonce; Native rejects any response MAC,
//! status, body, nonce or identity mismatch before parsing a safe projection.
//! Responses are `{"version":1,"action":...,"catalog":[Catalog...]}` with only
//! `connection_ref`, `label`, `method`, `status` and `models[{id,label?,
//! capabilities}]`; native account/credential/client/scope/token/metadata
//! never crosses this boundary. A fixed synthetic vector is in
//! `tests/fixtures/managed-switch-rpc.json`.

use super::{
    config_format, document, editor, json_name, open_at, reject_acl, undo, Directory, Plans, Stamp,
    Target,
};
use crate::error::Code;
use crate::services;
use crate::settings::{Settings, SettingsStore};
use base64::{engine::general_purpose::URL_SAFE_NO_PAD, Engine};
use serde::{Deserialize, Serialize};
use serde_json::{Map, Value};
use std::{
    collections::{BTreeMap, BTreeSet},
    fs::{self, File},
    io::{Read, Write},
    os::{
        fd::AsRawFd,
        unix::fs::{MetadataExt, PermissionsExt},
    },
    path::{Path, PathBuf},
    sync::{Arc, Mutex},
    time::{SystemTime, UNIX_EPOCH},
};
use tauri::Manager;

pub(super) const MANAGED_PROVIDER_ID: &str = "modelrouter-managed";
pub(super) const MANAGED_MODEL_ID: &str = "modelresponses";
pub(super) const MANAGED_MODEL_REF: &str = "modelrouter-managed/modelresponses";
pub(super) const RPC_PATH: &str = "/v1/modelrouter-managed/rpc";
const RPC_DOMAIN: &str = "modelrouter-managed-rpc-v1";
const RPC_VERSION_HEADER: &str = "x-modelrouter-managed-version";
const RPC_NONCE_HEADER: &str = "x-modelrouter-managed-nonce";
const RPC_MAC_HEADER: &str = "x-modelrouter-managed-mac";
const MAX_RENDEZVOUS: usize = 8 * 1024;
const MAX_RPC_BODY: usize = 64 * 1024;
const MAX_ACCOUNTS: usize = 64;
const MAX_MODELS: usize = 64;
#[cfg(target_os = "macos")]
const REFUSAL_ATTR: &std::ffi::CStr = c"local.modelrouter.managed.setup-refusal";
#[cfg(target_os = "macos")]
const UNSUPPORTED_CODE: &str = "opencode_version_unsupported";
#[cfg(target_os = "macos")]
const UNSUPPORTED_MESSAGE: &str = "因宿主版本不受支持而停止；暂仅允许 OpenCode 2.4.2";

#[cfg(debug_assertions)]
pub(crate) mod managed_probe;

#[derive(Clone, Debug, Serialize, Deserialize, PartialEq, Eq)]
#[serde(deny_unknown_fields)]
pub(super) struct ManagedBinding {
    version: u32,
    scope_id: String,
    instance_id: String,
    location: String,
    /// Canonical decimal Core scope epoch. The D5 rendezvous keeps its own
    /// `pairing_epoch` key but binds the same value.
    epoch: String,
}

#[derive(Clone, Debug, Serialize, Deserialize, PartialEq, Eq)]
#[serde(deny_unknown_fields)]
struct Rendezvous {
    version: u32,
    scope_id: String,
    instance_id: String,
    location: String,
    pairing_epoch: String,
    bridge_epoch: String,
    pid: u32,
    process_start_sec: u64,
    process_start_usec: u64,
    expires_at: String,
    port: u16,
    rpc_key: String,
}

#[derive(Clone, Debug, Serialize)]
pub struct UnsupportedStatus {
    code: &'static str,
    message: &'static str,
}

#[derive(Clone, Debug, Serialize)]
pub struct StatusTarget {
    path: PathBuf,
    is_default: bool,
    generation: String,
}

#[derive(Clone, Debug, Serialize)]
pub struct Status {
    target: StatusTarget,
    configured: bool,
    paired: bool,
    bridge_ready: bool,
    accounts_available: bool,
    identify_supported: bool,
    resource_ready: bool,
    instance_label: Option<String>,
    location: Option<String>,
    expires_at: Option<String>,
    unsupported: Option<UnsupportedStatus>,
    model: &'static str,
}

#[derive(Clone, Debug, Serialize)]
pub struct Preview {
    id: u64,
    path: PathBuf,
    generation: String,
    lines: Vec<String>,
}

#[derive(Clone, Debug, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct PreviewRequest {
    scope_id: String,
    generation: String,
}

#[derive(Clone, Debug, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct WriteRequest {
    scope_id: String,
    generation: String,
    plan_id: String,
}

#[derive(Clone, Debug, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct UndoPreviewRequest {
    scope_id: String,
    generation: String,
    undo_id: String,
}

#[derive(Clone, Copy, Debug, Serialize)]
#[serde(rename_all = "snake_case")]
pub enum WriteStatus {
    Saved,
}

#[derive(Clone, Debug, Serialize)]
pub struct WriteResult {
    path: PathBuf,
    generation: String,
    undo_id: String,
    status: WriteStatus,
}

#[derive(Clone, Debug, Serialize, Deserialize, PartialEq, Eq)]
#[serde(deny_unknown_fields)]
pub struct Model {
    id: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    label: Option<String>,
    capabilities: Vec<String>,
}

#[derive(Clone, Debug, Serialize, Deserialize, PartialEq, Eq)]
#[serde(deny_unknown_fields)]
pub struct Catalog {
    connection_ref: String,
    label: String,
    method: String,
    status: String,
    models: Vec<Model>,
}

#[derive(Clone, Debug, Serialize, PartialEq, Eq)]
pub struct CatalogList {
    catalog: Vec<Catalog>,
}

#[derive(Clone, Debug, Serialize, Deserialize, PartialEq, Eq)]
#[serde(tag = "kind", rename_all = "snake_case", deny_unknown_fields)]
pub enum ManagedTarget {
    Api {
        endpoint: String,
        provider: String,
        model: String,
        /// Final contract: the Core 64-hex configuration digest, not a decimal
        /// managed generation.
        config_revision: String,
    },
    Subscription {
        connection_ref: String,
        model: String,
    },
}

#[derive(Clone, Debug, Serialize, Deserialize, PartialEq, Eq)]
#[serde(deny_unknown_fields)]
pub struct PendingSelection {
    selection_revision: String,
    target: ManagedTarget,
    set_at: String,
}

#[derive(Clone, Debug, Serialize, Deserialize, PartialEq, Eq)]
#[serde(deny_unknown_fields)]
pub struct CurrentBinding {
    binding_id: String,
    session_hash: String,
    human_root_hash: String,
    selection_revision: String,
    target: ManagedTarget,
    claimed_at: String,
    expires_at: String,
}

#[derive(Clone, Debug, Serialize, Deserialize, PartialEq, Eq)]
#[serde(deny_unknown_fields)]
pub struct Capabilities {
    allocation_supported: bool,
    automatic_retry: bool,
}

#[derive(Clone, Debug, Serialize, Deserialize, PartialEq, Eq)]
#[serde(deny_unknown_fields)]
pub struct ScopeProjection {
    scope_id: String,
    instance_id: String,
    location: String,
    epoch: String,
    selection_revision: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    catalog_revision: Option<String>,
    /// Final contract: a multi-account catalog, never a single account.
    catalog: Vec<Catalog>,
    pending: Option<PendingSelection>,
    current: Option<CurrentBinding>,
    status: String,
    capabilities: Capabilities,
}

#[derive(Clone, Debug, Serialize, Deserialize, PartialEq, Eq)]
#[serde(deny_unknown_fields)]
pub struct ScopeList {
    scopes: Vec<ScopeProjection>,
}

#[derive(Clone, Debug, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct PairRequest {
    instance_id: String,
    location: String,
    /// Advisory compatibility field. Native generates the authoritative scope
    /// epoch: a random seed on the first pairing, then strictly above every
    /// epoch known for the same instance/location. A value supplied by the
    /// plugin/UI is ignored.
    #[serde(default)]
    #[allow(dead_code)]
    epoch: Option<String>,
}

#[derive(Clone, Debug, Serialize, PartialEq, Eq)]
pub struct PairReceipt {
    scope: ScopeProjection,
    expires_at: String,
}

#[derive(Clone, Debug, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct SelectionRequest {
    selection_revision: String,
    target: ManagedTarget,
}

#[derive(Clone, Debug, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct RevokeResult {
    revoked: bool,
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct PairResultWire {
    scope: ScopeProjection,
    capability: String,
    expires_at: String,
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct ErrorEnvelope {
    error: ErrorBody,
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct ErrorBody {
    code: String,
    #[allow(dead_code)]
    message: String,
}

/// The managed control routes return stable machine-readable codes. Preserve
/// them for the WebView instead of flattening every failure into `connect_failed`.
#[derive(Clone, Debug, Serialize, PartialEq, Eq)]
#[serde(transparent)]
pub struct CommandError(String);

impl CommandError {
    fn new(code: impl Into<String>) -> Self {
        let code = code.into();
        if !code.is_empty()
            && code.len() <= 64
            && code
                .bytes()
                .all(|b| b.is_ascii_lowercase() || b.is_ascii_digit() || b == b'_')
        {
            Self(code)
        } else {
            Self("protocol".into())
        }
    }
}

impl From<Code> for CommandError {
    fn from(code: Code) -> Self {
        let name = match code {
            Code::OpencodeConflict => "opencode_conflict",
            Code::OpencodeUnsupported => "opencode_unsupported",
            Code::OpencodeRecoveryRequired => "opencode_recovery_required",
            Code::InvalidRequest => "invalid_request",
            Code::Protocol => "protocol",
            Code::SettingsInvalid => "settings_invalid",
            Code::ConfigInvalid => "config_invalid",
            Code::ConnectFailed => "connect_failed",
            Code::Timeout => "timeout",
            Code::TooLarge => "too_large",
            Code::Io => "io",
            Code::Unsupported => "unsupported",
            Code::RevisionConflict => "selection_conflict",
            _ => "native_error",
        };
        Self(name.into())
    }
}

#[derive(Clone, Debug, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct IdentifyRequest {
    scope_id: String,
    connection_refs: Vec<String>,
    confirmed: bool,
}

#[derive(Clone, Debug, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
struct RpcResponse {
    version: u32,
    action: String,
    catalog: Vec<Catalog>,
}

#[derive(Serialize)]
struct RpcRequest<'a, T> {
    version: u32,
    action: &'a str,
    payload: T,
}

#[derive(Serialize)]
struct Empty {}

#[derive(Serialize)]
struct IdentifyPayload<'a> {
    connection_refs: &'a [String],
}

#[derive(Clone, Debug)]
pub(super) struct ManagedPaths {
    root: PathBuf,
}

impl ManagedPaths {
    pub(super) fn from_store(store: &SettingsStore) -> Self {
        Self::from_root(store.app_config_dir().join("opencode-managed"))
    }

    fn from_root(root: PathBuf) -> Self {
        Self { root }
    }

    fn scope(&self, scope_id: &str) -> Result<ScopePaths, Code> {
        if !valid_scope_id(scope_id) {
            return Err(Code::SettingsInvalid);
        }
        Ok(ScopePaths::from_root(
            self.root.join("scopes").join(scope_id),
        ))
    }
}

#[derive(Clone, Debug)]
struct ScopePaths {
    root: PathBuf,
    binding: PathBuf,
    capability: PathBuf,
    rendezvous: PathBuf,
}

impl ScopePaths {
    fn from_root(root: PathBuf) -> Self {
        Self {
            binding: root.join("binding.json"),
            capability: root.join("capability.json"),
            rendezvous: root.join("rendezvous.json"),
            root,
        }
    }

    fn open_root(&self) -> Result<Directory, Code> {
        let directory = Directory::open(&self.root)?;
        if !directory.missing.is_empty() {
            return Err(Code::SettingsInvalid);
        }
        verify_private_root(&directory)?;
        Ok(directory)
    }

    fn create_root(&self) -> Result<Directory, Code> {
        let directory = Directory::open(&self.root)?;
        let directory = if directory.missing.is_empty() {
            directory
        } else {
            directory.create()?
        };
        verify_private_root(&directory)?;
        Ok(directory)
    }
}

fn verify_private_root(directory: &Directory) -> Result<(), Code> {
    let metadata = directory.file.metadata().map_err(|_| Code::Io)?;
    if !metadata.is_dir()
        || metadata.uid() != unsafe { libc::getuid() }
        || metadata.mode() & 0o7777 != 0o700
    {
        return Err(Code::SettingsInvalid);
    }
    reject_acl(&directory.file)
}

fn read_binding(paths: &ScopePaths) -> Result<ManagedBinding, Code> {
    open_binding(paths).map(|(_, binding)| binding)
}

fn open_binding(paths: &ScopePaths) -> Result<(File, ManagedBinding), Code> {
    let directory = paths.open_root()?;
    let name = paths
        .binding
        .file_name()
        .and_then(|name| name.to_str())
        .ok_or(Code::SettingsInvalid)?;
    let file = open_at(&directory.file, name.as_ref(), libc::O_RDONLY, 0)
        .map_err(|_| Code::SettingsInvalid)?;
    let metadata = file.metadata().map_err(|_| Code::Io)?;
    if !metadata.is_file()
        || metadata.uid() != unsafe { libc::getuid() }
        || metadata.mode() & 0o777 != 0o600
    {
        return Err(Code::SettingsInvalid);
    }
    reject_acl(&file)?;
    let raw = read_bounded(&file, MAX_RENDEZVOUS)?;
    if !crate::manager::no_duplicate_keys(&raw) {
        return Err(Code::SettingsInvalid);
    }
    let binding: ManagedBinding =
        serde_json::from_slice(&raw).map_err(|_| Code::SettingsInvalid)?;
    validate_binding(&binding)?;
    Ok((file, binding))
}

fn write_binding(paths: &ScopePaths, binding: &ManagedBinding) -> Result<(), Code> {
    validate_binding(binding)?;
    let directory = paths.create_root()?;
    let raw = serde_json::to_vec(binding).map_err(|_| Code::Io)?;
    write_private_at(&directory, "binding.json", &raw)
}

fn read_capability_metadata(paths: &ScopePaths) -> Result<(), Code> {
    let directory = paths.open_root()?;
    let file = open_at(
        &directory.file,
        "capability.json".as_ref(),
        libc::O_RDONLY,
        0,
    )
    .map_err(|_| Code::SettingsInvalid)?;
    let metadata = file.metadata().map_err(|_| Code::Io)?;
    if !metadata.is_file()
        || metadata.uid() != unsafe { libc::getuid() }
        || metadata.mode() & 0o777 != 0o600
    {
        return Err(Code::SettingsInvalid);
    }
    reject_acl(&file)
}

fn write_private_at(directory: &Directory, name: &str, raw: &[u8]) -> Result<(), Code> {
    let stamp = SystemTime::now()
        .duration_since(UNIX_EPOCH)
        .map_err(|_| Code::Io)?
        .as_nanos();
    let temp = format!(".{name}.{}.{}.tmp", std::process::id(), stamp);
    let mut file = open_at(
        &directory.file,
        temp.as_ref(),
        libc::O_WRONLY | libc::O_CREAT | libc::O_EXCL,
        0o600,
    )
    .map_err(|_| Code::Io)?;
    let result = (|| {
        file.set_permissions(fs::Permissions::from_mode(0o600))
            .map_err(|_| Code::Io)?;
        reject_acl(&file)?;
        file.write_all(raw).map_err(|_| Code::Io)?;
        file.sync_all().map_err(|_| Code::Io)?;
        let temp = super::cname(temp.as_ref())?;
        let target = super::cname(name.as_ref())?;
        let result = unsafe {
            libc::renameat(
                directory.file.as_raw_fd(),
                temp.as_ptr(),
                directory.file.as_raw_fd(),
                target.as_ptr(),
            )
        };
        if result != 0 {
            return Err(Code::Io);
        }
        directory.file.sync_all().map_err(|_| Code::Io)
    })();
    if let Ok(temp) = super::cname(temp.as_ref()) {
        unsafe {
            libc::unlinkat(directory.file.as_raw_fd(), temp.as_ptr(), 0);
        }
    }
    result
}

fn read_rendezvous(
    paths: &ScopePaths,
    binding: &ManagedBinding,
    now: u64,
) -> Result<Rendezvous, Code> {
    let directory = paths.open_root()?;
    let name = paths
        .rendezvous
        .file_name()
        .and_then(|name| name.to_str())
        .ok_or(Code::SettingsInvalid)?;
    let file = open_at(&directory.file, name.as_ref(), libc::O_RDONLY, 0)
        .map_err(|_| Code::SettingsInvalid)?;
    let metadata = file.metadata().map_err(|_| Code::Io)?;
    if !metadata.is_file()
        || metadata.uid() != unsafe { libc::getuid() }
        || metadata.mode() & 0o777 != 0o600
    {
        return Err(Code::SettingsInvalid);
    }
    reject_acl(&file)?;
    let raw = read_bounded(file, MAX_RENDEZVOUS)?;
    if !crate::manager::no_duplicate_keys(&raw) {
        return Err(Code::Protocol);
    }
    let rendezvous: Rendezvous = serde_json::from_slice(&raw).map_err(|_| Code::Protocol)?;
    validate_rendezvous(&rendezvous, binding, now)?;
    verify_rendezvous_process(&rendezvous)?;
    #[cfg(debug_assertions)]
    if let Ok(verified) =
        managed_probe::FIXTURE_CORE.try_with(|fixture| fixture.verify_bridge(rendezvous.pid))
    {
        verified?;
    }
    Ok(rendezvous)
}

/// A refusal describes only the last attempt for the enabled binding, not a live host.
fn unsupported_for_status(
    scope_configured: bool,
    bridge_ready: bool,
    binding: Option<&ManagedBinding>,
    scope: Option<&ScopePaths>,
) -> Option<UnsupportedStatus> {
    if !scope_configured || bridge_ready {
        return None;
    }
    #[cfg(target_os = "macos")]
    {
        let (file, opened) = open_binding(scope?).ok()?;
        let info = file.metadata().ok()?;
        if &opened != binding? || info.nlink() != 1 || info.mode() & 0o7777 != 0o600 {
            return None;
        }
        let mut raw = [0u8; UNSUPPORTED_CODE.len()];
        let len = unsafe {
            libc::fgetxattr(
                file.as_raw_fd(),
                REFUSAL_ATTR.as_ptr(),
                raw.as_mut_ptr().cast(),
                raw.len(),
                0,
                0,
            )
        };
        if len == raw.len() as isize && raw == UNSUPPORTED_CODE.as_bytes() {
            return Some(UnsupportedStatus {
                code: UNSUPPORTED_CODE,
                message: UNSUPPORTED_MESSAGE,
            });
        }
    }
    #[cfg(not(target_os = "macos"))]
    let _ = (binding, scope);
    None
}

fn read_bounded(mut file: impl Read, limit: usize) -> Result<Vec<u8>, Code> {
    let mut raw = Vec::new();
    Read::by_ref(&mut file)
        .take((limit + 1) as u64)
        .read_to_end(&mut raw)
        .map_err(|_| Code::Io)?;
    if raw.len() > limit {
        return Err(Code::TooLarge);
    }
    Ok(raw)
}

fn validate_binding(binding: &ManagedBinding) -> Result<(), Code> {
    if binding.version != 1
        || !valid_scope_id(&binding.scope_id)
        || !text(&binding.instance_id, 256)
        || normalize_location(&binding.location)? != binding.location
        || !decimal(&binding.epoch)
    {
        return Err(Code::SettingsInvalid);
    }
    Ok(())
}

fn validate_rendezvous(
    rendezvous: &Rendezvous,
    binding: &ManagedBinding,
    now: u64,
) -> Result<(), Code> {
    if rendezvous.version != 1
        || rendezvous.scope_id != binding.scope_id
        || rendezvous.instance_id != binding.instance_id
        || rendezvous.location != binding.location
        || rendezvous.pairing_epoch != binding.epoch
        || !valid_scope_id(&rendezvous.scope_id)
        || !text(&rendezvous.instance_id, 256)
        || normalize_location(&rendezvous.location)? != rendezvous.location
        || !decimal(&rendezvous.pairing_epoch)
        || !base64url_43(&rendezvous.bridge_epoch)
        || rendezvous.pid == 0
        || rendezvous.process_start_sec == 0
        || rendezvous.process_start_usec >= 1_000_000
        || rendezvous.port < 1024
        || !base64url_43(&rendezvous.rpc_key)
    {
        return Err(Code::Protocol);
    }
    let expires = parse_rfc3339_utc(&rendezvous.expires_at)?;
    if expires <= now {
        return Err(Code::OpencodeConflict);
    }
    Ok(())
}

fn valid_scope_id(value: &str) -> bool {
    value.len() == 32
        && value
            .bytes()
            .all(|b| b.is_ascii_digit() || (b'a'..=b'f').contains(&b))
}

fn decimal(value: &str) -> bool {
    !value.is_empty()
        && value.len() <= 19
        && (value == "0" || !value.starts_with('0'))
        && value.bytes().all(|b| b.is_ascii_digit())
}

fn base64url_43(value: &str) -> bool {
    value.len() == 43
        && value
            .bytes()
            .all(|b| b.is_ascii_alphanumeric() || b == b'-' || b == b'_')
}

fn text(value: &str, max: usize) -> bool {
    !value.is_empty() && value.len() <= max && !value.chars().any(char::is_control)
}

fn opaque(value: &str, max: usize) -> bool {
    !value.is_empty()
        && value.len() <= max
        && value
            .bytes()
            .all(|b| b.is_ascii_alphanumeric() || matches!(b, b'.' | b'_' | b'~' | b'-'))
}

fn binding_id(value: &str) -> bool {
    !value.is_empty()
        && value.len() <= 64
        && value
            .bytes()
            .all(|b| b.is_ascii_alphanumeric() || matches!(b, b'_' | b'-'))
}

fn model_token(value: &str) -> bool {
    !value.is_empty()
        && value.len() <= 64
        && value
            .bytes()
            .next()
            .is_some_and(|b| b.is_ascii_lowercase() || b.is_ascii_digit())
        && value.bytes().all(|b| {
            b.is_ascii_lowercase() || b.is_ascii_digit() || matches!(b, b'.' | b'_' | b'-')
        })
}

fn capability_token(value: &str) -> bool {
    !value.is_empty() && value.len() <= 32 && !value.chars().any(char::is_control)
}

fn normalize_location(value: &str) -> Result<String, Code> {
    if value.is_empty() || value.len() > 4096 || value.chars().any(char::is_control) {
        return Err(Code::SettingsInvalid);
    }
    let path = Path::new(value);
    if !path.is_absolute() || value.split('/').any(|part| part == "." || part == "..") {
        return Err(Code::SettingsInvalid);
    }
    let mut parts = Vec::new();
    for component in path.components() {
        match component {
            std::path::Component::RootDir => {}
            std::path::Component::Normal(part) => {
                let part = part.to_str().ok_or(Code::SettingsInvalid)?;
                if part.is_empty() || part == "." || part == ".." {
                    return Err(Code::SettingsInvalid);
                }
                parts.push(part);
            }
            _ => return Err(Code::SettingsInvalid),
        }
    }
    if parts.is_empty() {
        return Ok("/".into());
    }
    Ok(format!("/{}", parts.join("/")))
}

fn parse_rfc3339_utc(value: &str) -> Result<u64, Code> {
    let bytes = value.as_bytes();
    if bytes.len() < 20 || bytes.last() != Some(&b'Z') {
        return Err(Code::Protocol);
    }
    let mut body = &value[..value.len() - 1];
    if let Some((base, fraction)) = body.split_once('.') {
        if fraction.is_empty()
            || fraction.len() > 9
            || !fraction.bytes().all(|b| b.is_ascii_digit())
        {
            return Err(Code::Protocol);
        }
        body = base;
    }
    if body.len() != 19
        || body.as_bytes().get(4) != Some(&b'-')
        || body.as_bytes().get(7) != Some(&b'-')
        || body.as_bytes().get(10) != Some(&b'T')
        || body.as_bytes().get(13) != Some(&b':')
        || body.as_bytes().get(16) != Some(&b':')
    {
        return Err(Code::Protocol);
    }
    let number = |start: usize, len: usize| -> Result<i64, Code> {
        body.get(start..start + len)
            .filter(|part| part.bytes().all(|b| b.is_ascii_digit()))
            .ok_or(Code::Protocol)?
            .parse()
            .map_err(|_| Code::Protocol)
    };
    let year = number(0, 4)?;
    let month = number(5, 2)?;
    let day = number(8, 2)?;
    let hour = number(11, 2)?;
    let minute = number(14, 2)?;
    let second = number(17, 2)?;
    if !(1970..=9999).contains(&year)
        || !(1..=12).contains(&month)
        || !(1..=days_in_month(year, month)).contains(&day)
        || !(0..=23).contains(&hour)
        || !(0..=59).contains(&minute)
        || !(0..=59).contains(&second)
    {
        return Err(Code::Protocol);
    }
    let days = days_from_civil(year, month, day);
    let seconds = days
        .checked_mul(86_400)
        .and_then(|value| value.checked_add(hour * 3600 + minute * 60 + second))
        .filter(|value| *value >= 0)
        .ok_or(Code::Protocol)?;
    Ok(seconds as u64)
}

fn days_in_month(year: i64, month: i64) -> i64 {
    match month {
        1 | 3 | 5 | 7 | 8 | 10 | 12 => 31,
        4 | 6 | 9 | 11 => 30,
        2 if year % 4 == 0 && (year % 100 != 0 || year % 400 == 0) => 29,
        2 => 28,
        _ => 0,
    }
}

fn days_from_civil(year: i64, month: i64, day: i64) -> i64 {
    let year = if month <= 2 { year - 1 } else { year };
    let era = if year >= 0 { year } else { year - 399 } / 400;
    let year_of_era = year - era * 400;
    let day_of_year = (153 * (month + if month > 2 { -3 } else { 9 }) + 2) / 5 + day - 1;
    let day_of_era = year_of_era * 365 + year_of_era / 4 - year_of_era / 100 + day_of_year;
    era * 146_097 + day_of_era - 719_468
}

fn now_unix() -> Result<u64, Code> {
    Ok(SystemTime::now()
        .duration_since(UNIX_EPOCH)
        .map_err(|_| Code::Io)?
        .as_secs())
}

#[cfg(target_os = "macos")]
fn verify_rendezvous_process(rendezvous: &Rendezvous) -> Result<(), Code> {
    let (sec, usec) = process_start_identity(rendezvous.pid)?;
    if sec != rendezvous.process_start_sec || usec != rendezvous.process_start_usec {
        return Err(Code::OpencodeConflict);
    }
    if !listener_matches(rendezvous.pid, rendezvous.port)? {
        return Err(Code::OpencodeConflict);
    }
    Ok(())
}

#[cfg(not(target_os = "macos"))]
fn verify_rendezvous_process(_: &Rendezvous) -> Result<(), Code> {
    // No safe native process/listener fact helper on this platform. Fail closed
    // instead of trusting a file-provided PID or port.
    Err(Code::Unsupported)
}

#[cfg(target_os = "macos")]
fn process_start_identity(pid: u32) -> Result<(u64, u64), Code> {
    if pid == 0 || pid > i32::MAX as u32 {
        return Err(Code::Protocol);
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
        return Err(Code::OpencodeConflict);
    }
    Ok((info.pbi_start_tvsec, info.pbi_start_tvusec))
}

#[cfg(target_os = "macos")]
fn listener_matches(pid: u32, port: u16) -> Result<bool, Code> {
    const PROC_PIDFDSOCKETINFO: libc::c_int = 3;
    const PROX_FDTYPE_SOCKET: u32 = 2;
    const SOCKINFO_TCP: i32 = 2;
    const TSI_S_LISTEN: i32 = 1;
    const SOCKET_FDINFO_SIZE: usize = 792;
    const SOI_KIND: usize = 24 + 232;
    const INSI_LPORT: usize = 24 + 244;
    const TCPSI_STATE: usize = 24 + 320;
    if pid == 0 || pid > i32::MAX as u32 || port < 1024 {
        return Ok(false);
    }
    let mut fds = vec![
        libc::proc_fdinfo {
            proc_fd: 0,
            proc_fdtype: 0,
        };
        4096
    ];
    let entry = std::mem::size_of::<libc::proc_fdinfo>();
    let bytes = unsafe {
        libc::proc_pidinfo(
            pid as i32,
            libc::PROC_PIDLISTFDS,
            0,
            fds.as_mut_ptr().cast(),
            (fds.len() * entry) as i32,
        )
    };
    if bytes <= 0 {
        return Err(Code::OpencodeConflict);
    }
    let count = (bytes as usize / entry).min(fds.len());
    for fd in fds.iter().take(count) {
        if fd.proc_fdtype != PROX_FDTYPE_SOCKET {
            continue;
        }
        let mut buffer = [0u8; SOCKET_FDINFO_SIZE];
        let read = unsafe {
            libc::proc_pidfdinfo(
                pid as i32,
                fd.proc_fd,
                PROC_PIDFDSOCKETINFO,
                buffer.as_mut_ptr().cast(),
                SOCKET_FDINFO_SIZE as i32,
            )
        };
        if read != SOCKET_FDINFO_SIZE as i32 {
            continue;
        }
        let kind = i32::from_ne_bytes(
            buffer[SOI_KIND..SOI_KIND + 4]
                .try_into()
                .map_err(|_| Code::Protocol)?,
        );
        // The kernel stores the in_sockinfo port fields in network byte order
        // even though the header types them as int.
        let local = u16::from_be_bytes([buffer[INSI_LPORT], buffer[INSI_LPORT + 1]]);
        let state = i32::from_ne_bytes(
            buffer[TCPSI_STATE..TCPSI_STATE + 4]
                .try_into()
                .map_err(|_| Code::Protocol)?,
        );
        if kind == SOCKINFO_TCP && local == port && state == TSI_S_LISTEN {
            return Ok(true);
        }
    }
    Ok(false)
}

#[cfg(not(target_os = "macos"))]
fn process_start_identity(_: u32) -> Result<(u64, u64), Code> {
    Err(Code::Unsupported)
}

#[cfg(not(target_os = "macos"))]
fn listener_matches(_: u32, _: u16) -> Result<bool, Code> {
    Err(Code::Unsupported)
}

struct ResourceBundle {
    /// The package directory URL is the plugin entry OpenCode 2.4.x accepts.
    directory: PathBuf,
    index: PathBuf,
    provider: PathBuf,
}

const PROVIDER_COMPANION_FILES: [&str; 3] = [
    "managed-provider-ai.mjs",
    "managed-provider-ai.json",
    "managed-provider-ai.LICENSE.txt",
];

fn resource_bundle_at(root: &Path) -> Result<ResourceBundle, Code> {
    if !root.is_absolute() {
        return Err(Code::SettingsInvalid);
    }
    if !fs::metadata(root)
        .map_err(|_| Code::OpencodeUnsupported)?
        .is_dir()
    {
        return Err(Code::OpencodeUnsupported);
    }
    let check = |name: &str| -> Result<PathBuf, Code> {
        let path = root.join(name);
        let link = fs::symlink_metadata(&path).map_err(|_| Code::OpencodeUnsupported)?;
        if link.file_type().is_symlink() || !link.is_file() {
            return Err(Code::OpencodeUnsupported);
        }
        Ok(path)
    };
    let manifest = check("package.json")?;
    let index = check("index.mjs")?;
    let provider = check("managed-provider.mjs")?;
    // `managed-provider.mjs` loads this entry; without it the provider package
    // cannot construct a model and the resource must not be reported ready.
    check("provider-entry.mjs")?;
    for name in PROVIDER_COMPANION_FILES {
        check(name)?;
    }
    // Host.resolve() reads `name`/`exports` from a local package directory. A
    // manifest that does not point at index.mjs would load nothing or another
    // file, so report the resource as not ready instead of writing a dead entry.
    let manifest: Value =
        serde_json::from_slice(&fs::read(&manifest).map_err(|_| Code::OpencodeUnsupported)?)
            .map_err(|_| Code::OpencodeUnsupported)?;
    let entry = manifest
        .get("exports")
        .and_then(|exports| exports.get("."))
        .and_then(Value::as_str)
        .or_else(|| manifest.get("main").and_then(Value::as_str));
    if entry.is_none_or(|entry| entry.trim_start_matches("./") != "index.mjs") {
        return Err(Code::OpencodeUnsupported);
    }
    Ok(ResourceBundle {
        directory: root.to_path_buf(),
        index,
        provider,
    })
}

#[cfg(debug_assertions)]
fn resource_entry(_app: &tauri::AppHandle) -> Result<ResourceBundle, Code> {
    if let Some(path) = std::env::var_os("MODELROUTER_MANAGED_RESOURCE_DIR") {
        let path = PathBuf::from(path);
        if !path.is_absolute() {
            return Err(Code::SettingsInvalid);
        }
        return resource_bundle_at(&path);
    }
    resource_bundle_at(
        &Path::new(env!("CARGO_MANIFEST_DIR")).join("resources/opencode-managed-switch"),
    )
}

#[cfg(not(debug_assertions))]
fn resource_entry(app: &tauri::AppHandle) -> Result<ResourceBundle, Code> {
    resource_bundle_at(
        &app.path()
            .resource_dir()
            .map_err(|_| Code::SettingsInvalid)?
            .join("resources/opencode-managed-switch"),
    )
}

fn file_url(path: &Path) -> Result<String, Code> {
    reqwest::Url::from_file_path(path)
        .map(|url| url.to_string())
        .map_err(|_| Code::SettingsInvalid)
}

#[cfg(test)]
fn fixture_binding(root: &Path) -> (ScopePaths, ManagedBinding) {
    let managed = ManagedPaths::from_root(root.join("opencode-managed"));
    let binding = ManagedBinding {
        version: 1,
        scope_id: "0123456789abcdef0123456789abcdef".into(),
        instance_id: "opencode-fixture".into(),
        location: "/synthetic/workspace".into(),
        epoch: "1".into(),
    };
    let paths = managed.scope(&binding.scope_id).unwrap();
    write_binding(&paths, &binding).unwrap();
    let dir = paths.open_root().unwrap();
    write_private_at(&dir, "capability.json", b"{\"capability\":\"synthetic\"}").unwrap();
    (paths, binding)
}

#[cfg(test)]
fn fixture_resource(root: &Path) -> ResourceBundle {
    let dir = root.join("resource");
    fs::create_dir_all(&dir).unwrap();
    fs::write(
        dir.join("package.json"),
        br#"{
  "name": "modelrouter-opencode-managed-switch",
  "type": "module",
  "main": "./index.mjs",
  "exports": {".": "./index.mjs"}
}"#,
    )
    .unwrap();
    fs::write(dir.join("index.mjs"), b"export default {}\n").unwrap();
    fs::write(
        dir.join("managed-provider.mjs"),
        b"export const model = () => ({})\n",
    )
    .unwrap();
    for name in [
        "managed-provider-ai.mjs",
        "managed-provider-ai.json",
        "managed-provider-ai.LICENSE.txt",
    ] {
        fs::write(dir.join(name), b"fixture\n").unwrap();
    }
    fs::write(dir.join("provider-entry.mjs"), b"fixture\n").unwrap();
    resource_bundle_at(&dir).unwrap()
}

// Test-only entry that runs the real managed preview and publish path, then
// returns the journal id an ordinary config-page undo would receive.
#[cfg(test)]
pub(super) fn enable_for_test(
    store: &SettingsStore,
    target: &Target,
    root: &Path,
) -> Result<String, Code> {
    let (paths, binding) = fixture_binding(root);
    let resource = fixture_resource(root);
    let (prepared, _) = preview_at(store, target, &paths, &binding, &resource)?;
    write_prepared(store, &prepared)
}

struct Patch {
    fields: Vec<undo::UndoField>,
    plugin_entry: Option<Value>,
}

fn managed_patch(
    current: &Value,
    binding: &ManagedBinding,
    paths: &ScopePaths,
    resource: &ResourceBundle,
) -> Result<Patch, Code> {
    let package = file_url(&resource.directory)?;
    let legacy_package = file_url(&resource.index)?;
    let mut fields = Vec::new();
    if current.get("$schema").is_none() {
        push_leaf(
            &mut fields,
            current,
            vec!["$schema".into()],
            Value::String("https://opencode.ai/config.json".into()),
        )?;
    }
    if current.get("model").is_some_and(|value| !value.is_string()) {
        return Err(Code::OpencodeConflict);
    }
    push_leaf(
        &mut fields,
        current,
        vec!["model".into()],
        Value::String(MANAGED_MODEL_REF.into()),
    )?;
    let providers = match current.get("providers") {
        Some(value) => Some(value.as_object().ok_or(Code::OpencodeConflict)?),
        None => None,
    };
    if providers
        .and_then(|providers| providers.get(MANAGED_PROVIDER_ID))
        .is_some_and(|value| !value.is_object())
    {
        return Err(Code::OpencodeConflict);
    }
    let local = providers
        .and_then(|providers| providers.get(MANAGED_PROVIDER_ID))
        .and_then(Value::as_object);
    if local
        .and_then(|value| value.get("settings"))
        .is_some_and(|value| !value.is_object())
        || local
            .and_then(|value| value.get("settings"))
            .and_then(|value| value.get("scope"))
            .is_some_and(|value| !value.is_object())
        || local
            .and_then(|value| value.get("models"))
            .is_some_and(|value| !value.is_object())
        || local
            .and_then(|value| value.get("models"))
            .and_then(|value| value.get(MANAGED_MODEL_ID))
            .is_some_and(|value| !value.is_object())
        || local
            .and_then(|value| value.get("models"))
            .and_then(|value| value.get(MANAGED_MODEL_ID))
            .and_then(|value| value.get("limit"))
            .is_some_and(|value| !value.is_object())
        || local
            .and_then(|value| value.get("compatibility"))
            .is_some_and(|value| !value.is_object())
    {
        return Err(Code::OpencodeConflict);
    }
    let include = local
        .and_then(|value| value.get("settings"))
        .and_then(|value| value.get("include"));
    if include.is_some_and(|value| !value.as_array().is_some_and(Vec::is_empty)) {
        return Err(Code::OpencodeUnsupported);
    }
    let compatibility = local
        .and_then(|value| value.get("compatibility"))
        .and_then(|value| value.get("supportsPromptCacheKey"));
    if compatibility.is_some_and(|value| value != &Value::Bool(false)) {
        return Err(Code::OpencodeUnsupported);
    }
    let provider = vec!["providers".into(), MANAGED_PROVIDER_ID.into()];
    let mut set = |suffix: &[&str], value: Value| -> Result<(), Code> {
        let mut path = provider.clone();
        path.extend(suffix.iter().map(|part| (*part).to_string()));
        push_leaf(&mut fields, current, path, value)
    };
    set(&["package"], Value::String(file_url(&resource.provider)?))?;
    set(
        &["name"],
        Value::String("ModelRouter managed Responses".into()),
    )?;
    set(
        &["settings", "capabilityFile"],
        Value::String(paths.capability.to_string_lossy().into_owned()),
    )?;
    set(
        &["settings", "pairingRoot"],
        Value::String(paths.root.to_string_lossy().into_owned()),
    )?;
    set(
        &["settings", "scope", "scope_id"],
        Value::String(binding.scope_id.clone()),
    )?;
    set(
        &["settings", "scope", "instance_id"],
        Value::String(binding.instance_id.clone()),
    )?;
    set(
        &["settings", "scope", "location"],
        Value::String(binding.location.clone()),
    )?;
    set(
        &["settings", "scope", "epoch"],
        Value::String(binding.epoch.clone()),
    )?;
    if include.is_none() {
        set(&["settings", "include"], Value::Array(vec![]))?;
    }
    if compatibility.is_none() {
        set(
            &["compatibility", "supportsPromptCacheKey"],
            Value::Bool(false),
        )?;
    }
    set(
        &["models", MANAGED_MODEL_ID, "name"],
        Value::String("Managed Responses".into()),
    )?;
    set(
        &["models", MANAGED_MODEL_ID, "limit", "context"],
        Value::from(200_000u64),
    )?;
    set(
        &["models", MANAGED_MODEL_ID, "limit", "output"],
        Value::from(32_000u64),
    )?;
    let desired_plugin = plugin_value(&package, binding, paths);
    let plugin_entry = match current.get("plugins") {
        Some(value) => {
            let array = value.as_array().ok_or(Code::OpencodeConflict)?;
            let mut existing = false;
            for entry in array {
                let entry_package = entry
                    .as_str()
                    .or_else(|| entry.get("package").and_then(Value::as_str));
                if !entry_package.is_some_and(|value| value == package || value == legacy_package) {
                    continue;
                }
                // Only this product's entry for this exact scope is
                // recognized. A stale scope/options pair must not silently
                // coexist with the provider being retargeted, and an old file
                // entry must not be duplicated by a second plugin.
                if entry.get("options") != desired_plugin.get("options") {
                    return Err(Code::OpencodeConflict);
                }
                existing = true;
            }
            if existing {
                None
            } else {
                Some(desired_plugin)
            }
        }
        None => Some(desired_plugin),
    };
    Ok(Patch {
        fields,
        plugin_entry,
    })
}

fn plugin_value(package: &str, binding: &ManagedBinding, paths: &ScopePaths) -> Value {
    serde_json::json!({
        "package": package,
        "options": {
            "pairing_root": paths.root.to_string_lossy(),
            "capability_file": paths.capability.to_string_lossy(),
            "scope_id": binding.scope_id,
            "instance_id": binding.instance_id,
            "location": binding.location,
            "epoch": binding.epoch,
        }
    })
}

fn get_path<'a>(value: &'a Value, path: &[String]) -> Option<&'a Value> {
    let mut current = value;
    for key in path {
        current = current.as_object()?.get(key)?;
    }
    Some(current)
}

fn push_leaf(
    changes: &mut Vec<undo::UndoField>,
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
    changes.push(undo::UndoField {
        path: path.clone(),
        before: get_path(current, &path).cloned(),
        after: Some(after),
    });
    Ok(())
}

fn apply_patch(raw: &[u8], format: document::Format, patch: &Patch) -> Result<Vec<u8>, Code> {
    let changes: Vec<_> = patch
        .fields
        .iter()
        .map(|field| document::FieldChange {
            path: field.path.clone(),
            value: field.after.clone(),
        })
        .collect();
    let mut next = document::apply(raw, format, &changes)?;
    if let Some(entry) = &patch.plugin_entry {
        let entry = serde_json::to_vec(entry).map_err(|_| Code::ConfigInvalid)?;
        next = document::append_array_entry(&next, format, "plugins", &entry)?;
    }
    Ok(next)
}

fn preview_lines(patch: &Patch) -> Vec<String> {
    let mut lines = Vec::new();
    if patch.fields.is_empty() && patch.plugin_entry.is_none() {
        lines.push("- 已启用；没有需要写入的字段".into());
        return lines;
    }
    for field in &patch.fields {
        let label = match field.path.as_slice() {
            [schema] if schema == "$schema" => "OpenCode 配置 schema 声明",
            [model] if model == "model" => "根模型 modelrouter-managed/modelresponses",
            [providers, provider, package]
                if providers == "providers"
                    && provider == MANAGED_PROVIDER_ID
                    && package == "package" =>
            {
                "modelrouter-managed 提供商包引用（路径不显示）"
            }
            [providers, provider, name]
                if providers == "providers"
                    && provider == MANAGED_PROVIDER_ID
                    && name == "name" =>
            {
                "modelrouter-managed 提供商名称"
            }
            [providers, provider, settings, key]
                if providers == "providers"
                    && provider == MANAGED_PROVIDER_ID
                    && settings == "settings"
                    && (key == "capabilityFile" || key == "pairingRoot") =>
            {
                "本机配对根/能力文件引用（值不显示）"
            }
            [providers, provider, settings, scope, _]
                if providers == "providers"
                    && provider == MANAGED_PROVIDER_ID
                    && settings == "settings"
                    && scope == "scope" =>
            {
                "scope/instance/location/epoch 绑定（值不显示）"
            }
            [providers, provider, settings, include]
                if providers == "providers"
                    && provider == MANAGED_PROVIDER_ID
                    && settings == "settings"
                    && include == "include" =>
            {
                "managed Responses include 保持为空"
            }
            [providers, provider, compatibility, key]
                if providers == "providers"
                    && provider == MANAGED_PROVIDER_ID
                    && compatibility == "compatibility"
                    && key == "supportsPromptCacheKey" =>
            {
                "关闭 managed Responses 的 prompt cache key"
            }
            [providers, provider, models, model, name]
                if providers == "providers"
                    && provider == MANAGED_PROVIDER_ID
                    && models == "models"
                    && model == MANAGED_MODEL_ID
                    && name == "name" =>
            {
                "managed 模型 modelresponses 名称"
            }
            [providers, provider, models, model, limit, _]
                if providers == "providers"
                    && provider == MANAGED_PROVIDER_ID
                    && models == "models"
                    && model == MANAGED_MODEL_ID
                    && limit == "limit" =>
            {
                "managed 模型上下文/输出上限"
            }
            _ => "managed 配置字段（值不显示）",
        };
        lines.push(format!("- 将写入{label}"));
    }
    if patch.plugin_entry.is_some() {
        lines.push("- 将追加独立 managed 插件入口（路径不显示）".into());
    }
    lines
}

fn configured(current: &Value, resource: &ResourceBundle) -> bool {
    let package = file_url(&resource.directory).ok();
    let legacy = file_url(&resource.index).ok();
    current.get("model").and_then(Value::as_str) == Some(MANAGED_MODEL_REF)
        && current["providers"][MANAGED_PROVIDER_ID]["models"][MANAGED_MODEL_ID].is_object()
        && current["plugins"].as_array().is_some_and(|array| {
            array.iter().any(|value| {
                let package_value = value
                    .as_str()
                    .or_else(|| value.get("package").and_then(Value::as_str));
                package_value.is_some_and(|value| {
                    package.as_deref() == Some(value) || legacy.as_deref() == Some(value)
                })
            })
        })
}

struct Prepared {
    scope_id: String,
    binding: Option<(ManagedBinding, ScopePaths)>,
    target: Target,
    directory: Directory,
    old: Option<(Vec<u8>, Stamp)>,
    next: Vec<u8>,
    fields: Vec<undo::UndoField>,
    owned_plugin: Option<undo::OwnedPluginChange>,
    settings: Settings,
    sibling: Option<editor::SiblingGuard>,
}

#[derive(Default)]
struct PlanState {
    serial: u64,
    prepared: Option<Prepared>,
}

#[derive(Default)]
pub struct PlansState(Mutex<PlanState>);

impl PlanState {
    fn next_id(&mut self) -> Result<u64, Code> {
        self.serial = self.serial.checked_add(1).ok_or(Code::Io)?;
        Ok(self.serial)
    }
}

type TargetSnapshot = (Directory, Option<(Vec<u8>, Stamp)>);

fn read_target(path: &Path) -> Result<TargetSnapshot, Code> {
    let name = json_name(path)?;
    let directory = Directory::open(path.parent().ok_or(Code::ConfigInvalid)?)?;
    let old = directory.read(name)?;
    Ok((directory, old))
}

fn current_value(old: Option<&(Vec<u8>, Stamp)>, format: document::Format) -> Result<Value, Code> {
    match old {
        Some((raw, _)) => Ok(document::parse(raw, format)?.value),
        None => Ok(Value::Object(Map::new())),
    }
}

fn preview_at(
    store: &SettingsStore,
    target: &Target,
    paths: &ScopePaths,
    binding: &ManagedBinding,
    resource: &ResourceBundle,
) -> Result<(Prepared, Vec<String>), Code> {
    let scope_id = binding.scope_id.clone();
    let (directory, old) = read_target(&target.path)?;
    let format = config_format(&target.path)?;
    let current = current_value(old.as_ref(), format)?;
    let patch = managed_patch(&current, binding, paths, resource)?;
    let next = match old.as_ref() {
        Some((raw, _)) => apply_patch(raw, format, &patch)?,
        None => {
            let base =
                serde_json::to_vec(&serde_json::json!({})).map_err(|_| Code::ConfigInvalid)?;
            apply_patch(&base, document::Format::Json, &patch)?
        }
    };
    let lines = preview_lines(&patch);
    let prepared = Prepared {
        scope_id,
        binding: Some((binding.clone(), paths.clone())),
        target: target.clone(),
        directory,
        old,
        next,
        fields: patch.fields,
        owned_plugin: patch
            .plugin_entry
            .map(|entry| undo::OwnedPluginChange { entry, after: true }),
        settings: store.get()?,
        sibling: editor::sibling_guard(target)?,
    };
    Ok((prepared, lines))
}

fn write_prepared(store: &SettingsStore, prepared: &Prepared) -> Result<String, Code> {
    if store.get()? != prepared.settings {
        return Err(Code::OpencodeConflict);
    }
    if let Some((binding, scope_paths)) = &prepared.binding {
        if read_binding(scope_paths).map_err(|_| Code::OpencodeConflict)? != *binding
            || read_capability_metadata(scope_paths).is_err()
        {
            return Err(Code::OpencodeConflict);
        }
    }
    let name = json_name(&prepared.target.path)?;
    prepared.directory.validate()?;
    reject_acl(&prepared.directory.file)?;
    if prepared.directory.read(name)? != prepared.old {
        return Err(Code::OpencodeConflict);
    }
    editor::publish_managed(
        store,
        &prepared.target,
        prepared.old.clone(),
        prepared.directory.identity()?,
        prepared.next.clone(),
        prepared.fields.clone(),
        prepared.owned_plugin.clone(),
        prepared.sibling.clone(),
    )
}

fn undo_preview_at(
    store: &SettingsStore,
    target: &Target,
    scope_id: &str,
    undo_id: &str,
) -> Result<(Prepared, Vec<String>), Code> {
    let (directory, old) = read_target(&target.path)?;
    let current = old.as_ref().ok_or(Code::OpencodeConflict)?.0.clone();
    let format = config_format(&target.path)?;
    let identity = directory.identity()?;
    undo::reconcile(
        store,
        &target.path,
        &identity,
        old.as_ref().map(|(raw, _)| raw.as_slice()),
        old.as_ref().map(|(_, stamp)| stamp),
    )?;
    let record = undo::load_completed(store, &target.path, &identity, undo_id)?;
    let legacy_token = super::legacy_default_token(store);
    let undo = undo::plan_undo(&record, &current, format, legacy_token.as_deref())?;
    let lines = vec!["- 将撤销上次 managed 配置写入；其他字段、插件和注释保留".into()];
    let prepared = Prepared {
        scope_id: scope_id.into(),
        binding: None,
        target: target.clone(),
        directory,
        old,
        next: undo.next,
        fields: undo.fields,
        owned_plugin: undo.owned_plugin,
        settings: store.get()?,
        sibling: editor::sibling_guard(target)?,
    };
    Ok((prepared, lines))
}

fn status_at(
    store: &SettingsStore,
    plans: &Plans,
    scope: Option<&ScopePaths>,
    resource: Option<&ResourceBundle>,
) -> Result<Status, Code> {
    let target = {
        let plans = plans.0.lock().map_err(|_| Code::Io)?;
        plans.target_for_display(store)?
    };
    let binding = scope.and_then(|paths| read_binding(paths).ok());
    let config = read_target(&target.path)
        .ok()
        .and_then(|(_, old)| old)
        .and_then(|(raw, _)| document::parse(&raw, config_format(&target.path).ok()?).ok());
    let configured = config
        .as_ref()
        .zip(resource)
        .is_some_and(|(document, resource)| configured(&document.value, resource));
    let scope_configured = configured
        && (|| {
            let plugins = config.as_ref()?.value.get("plugins")?.as_array()?;
            let package = file_url(&resource?.directory).ok()?;
            let expected = plugin_value(&package, binding.as_ref()?, scope?);
            Some(plugins.contains(&expected))
        })()
        .unwrap_or(false);
    let (paired, instance_label, location, expires_at, bridge_ready) = match (&binding, scope) {
        (Some(binding), Some(paths)) => {
            let capability_ready = read_capability_metadata(paths).is_ok();
            let rendezvous = read_rendezvous(paths, binding, now_unix()?).ok();
            (
                capability_ready,
                Some(binding.instance_id.clone()),
                Some(binding.location.clone()),
                rendezvous.as_ref().map(|value| value.expires_at.clone()),
                rendezvous.is_some(),
            )
        }
        _ => (false, None, None, None, false),
    };
    let resource_ready = resource.is_some();
    let unsupported =
        unsupported_for_status(scope_configured, bridge_ready, binding.as_ref(), scope);
    Ok(Status {
        // The managed wire keeps its original target shape; editor-only
        // `chosen`/`missing` never leak into this contract.
        target: StatusTarget {
            path: target.path,
            is_default: target.is_default,
            generation: target.generation,
        },
        configured,
        paired,
        bridge_ready,
        accounts_available: bridge_ready && resource_ready,
        identify_supported: bridge_ready && cfg!(target_os = "macos"),
        resource_ready,
        instance_label,
        location,
        expires_at,
        unsupported,
        model: MANAGED_MODEL_REF,
    })
}

#[tauri::command]
pub fn managed_status(app: tauri::AppHandle, scope_id: Option<String>) -> Result<Status, Code> {
    let store = app.state::<Arc<SettingsStore>>();
    let plans = app.state::<Plans>();
    let paths = ManagedPaths::from_store(&store);
    let scope = scope_id
        .as_deref()
        .map(|scope_id| paths.scope(scope_id))
        .transpose()?;
    let resource = resource_entry(&app).ok();
    status_at(&store, &plans, scope.as_ref(), resource.as_ref())
}

#[tauri::command]
pub async fn managed_preview(
    app: tauri::AppHandle,
    request: PreviewRequest,
) -> Result<Preview, Code> {
    let store = app.state::<Arc<SettingsStore>>();
    let _operation = store.reserve()?;
    let plans = app.state::<Plans>();
    let target = {
        let plans = plans.0.lock().map_err(|_| Code::Io)?;
        let target = plans.target_for_display(&store)?;
        if !plans.session_read_allowed() {
            return Err(Code::ConfigInvalid);
        }
        if request.generation != target.generation {
            return Err(Code::OpencodeConflict);
        }
        target
    };
    let paths = ManagedPaths::from_store(&store).scope(&request.scope_id)?;
    let binding = read_binding(&paths)?;
    read_capability_metadata(&paths)?;
    let resource = resource_entry(&app)?;
    let (prepared, lines) = preview_at(&store, &target, &paths, &binding, &resource)?;
    let state = app.state::<PlansState>();
    let mut state = state.0.lock().map_err(|_| Code::Io)?;
    let id = state.next_id()?;
    state.prepared = Some(prepared);
    Ok(Preview {
        id,
        path: target.path,
        generation: target.generation,
        lines,
    })
}

#[tauri::command]
pub async fn managed_enable(
    app: tauri::AppHandle,
    request: WriteRequest,
) -> Result<WriteResult, Code> {
    write_plan(&app, &request)
}

#[tauri::command]
pub async fn managed_undo_preview(
    app: tauri::AppHandle,
    request: UndoPreviewRequest,
) -> Result<Preview, Code> {
    let store = app.state::<Arc<SettingsStore>>();
    let _operation = store.reserve()?;
    let plans = app.state::<Plans>();
    let target = {
        let plans = plans.0.lock().map_err(|_| Code::Io)?;
        let target = plans.target_for_display(&store)?;
        if !plans.session_read_allowed() {
            return Err(Code::ConfigInvalid);
        }
        if request.generation != target.generation {
            return Err(Code::OpencodeConflict);
        }
        target
    };
    ManagedPaths::from_store(&store).scope(&request.scope_id)?;
    let (prepared, lines) = undo_preview_at(&store, &target, &request.scope_id, &request.undo_id)?;
    let state = app.state::<PlansState>();
    let mut state = state.0.lock().map_err(|_| Code::Io)?;
    let id = state.next_id()?;
    state.prepared = Some(prepared);
    Ok(Preview {
        id,
        path: target.path,
        generation: target.generation,
        lines,
    })
}

#[tauri::command]
pub async fn managed_undo(
    app: tauri::AppHandle,
    request: WriteRequest,
) -> Result<WriteResult, Code> {
    write_plan(&app, &request)
}

fn write_plan(app: &tauri::AppHandle, request: &WriteRequest) -> Result<WriteResult, Code> {
    let store = app.state::<Arc<SettingsStore>>();
    let _operation = store.reserve()?;
    let plans = app.state::<Plans>();
    let target = {
        let plans = plans.0.lock().map_err(|_| Code::Io)?;
        let target = plans.target_for_display(&store)?;
        if !plans.session_read_allowed() {
            return Err(Code::ConfigInvalid);
        }
        if request.generation != target.generation {
            return Err(Code::OpencodeConflict);
        }
        target
    };
    let state = app.state::<PlansState>();
    let prepared = {
        let mut state = state.0.lock().map_err(|_| Code::Io)?;
        let prepared = state.prepared.take().ok_or(Code::OpencodeConflict)?;
        if request.plan_id != state.serial.to_string() {
            return Err(Code::OpencodeConflict);
        }
        prepared
    };
    ManagedPaths::from_store(&store).scope(&request.scope_id)?;
    if prepared.scope_id != request.scope_id
        || prepared.target.path != target.path
        || prepared.target.generation != target.generation
        || prepared.settings != store.get()?
    {
        return Err(Code::OpencodeConflict);
    }
    let undo_id = plans
        .0
        .lock()
        .map_err(|_| Code::Io)?
        .publish_selected(|| write_prepared(&store, &prepared))?;
    Ok(WriteResult {
        path: target.path,
        generation: target.generation,
        undo_id,
        status: WriteStatus::Saved,
    })
}

#[derive(Default)]
pub struct AccountsState(Mutex<AccountsInner>);

#[derive(Default)]
struct AccountsInner {
    listed: BTreeMap<String, BTreeSet<String>>,
}

async fn list_accounts_at(
    paths: &ScopePaths,
    binding: &ManagedBinding,
    state: &AccountsState,
) -> Result<CatalogList, Code> {
    let rendezvous = read_rendezvous(paths, binding, now_unix()?)?;
    let nonce = random_nonce()?;
    let body = serde_json::to_vec(&RpcRequest {
        version: 1,
        action: "listAccounts",
        payload: Empty {},
    })
    .map_err(|_| Code::Protocol)?;
    let response = rpc(&rendezvous, &nonce, "listAccounts", &body).await?;
    let catalog = validate_catalog(response)?;
    let refs = catalog
        .iter()
        .map(|account| account.connection_ref.clone())
        .collect();
    state
        .0
        .lock()
        .map_err(|_| Code::Io)?
        .listed
        .insert(binding.scope_id.clone(), refs);
    Ok(CatalogList { catalog })
}

async fn identify_accounts_at(
    paths: &ScopePaths,
    binding: &ManagedBinding,
    state: &AccountsState,
    request: &IdentifyRequest,
) -> Result<CatalogList, Code> {
    if !request.confirmed {
        return Err(Code::InvalidRequest);
    }
    if request.connection_refs.is_empty()
        || request.connection_refs.len() > 64
        || request
            .connection_refs
            .iter()
            .any(|value| !opaque(value, 256))
    {
        return Err(Code::InvalidRequest);
    }
    let mut seen = BTreeSet::new();
    for value in &request.connection_refs {
        if !seen.insert(value.clone()) {
            return Err(Code::InvalidRequest);
        }
    }
    let listed = state
        .0
        .lock()
        .map_err(|_| Code::Io)?
        .listed
        .get(&request.scope_id)
        .cloned()
        .ok_or(Code::InvalidRequest)?;
    if request
        .connection_refs
        .iter()
        .any(|value| !listed.contains(value))
    {
        return Err(Code::InvalidRequest);
    }
    let rendezvous = read_rendezvous(paths, binding, now_unix()?)?;
    let nonce = random_nonce()?;
    let body = serde_json::to_vec(&RpcRequest {
        version: 1,
        action: "identifyAccounts",
        payload: IdentifyPayload {
            connection_refs: &request.connection_refs,
        },
    })
    .map_err(|_| Code::Protocol)?;
    let response = rpc(&rendezvous, &nonce, "identifyAccounts", &body).await?;
    let catalog = validate_catalog(response)?;
    if catalog
        .iter()
        .any(|account| !request.connection_refs.contains(&account.connection_ref))
    {
        return Err(Code::Protocol);
    }
    Ok(CatalogList { catalog })
}

#[tauri::command]
pub async fn managed_accounts_list(
    app: tauri::AppHandle,
    scope_id: String,
) -> Result<CatalogList, Code> {
    let store = app.state::<Arc<SettingsStore>>();
    let paths = ManagedPaths::from_store(&store).scope(&scope_id)?;
    let binding = read_binding(&paths)?;
    let state = app.state::<AccountsState>();
    list_accounts_at(&paths, &binding, &state).await
}

#[tauri::command]
pub async fn managed_accounts_identify(
    app: tauri::AppHandle,
    request: IdentifyRequest,
) -> Result<CatalogList, Code> {
    let store = app.state::<Arc<SettingsStore>>();
    let paths = ManagedPaths::from_store(&store).scope(&request.scope_id)?;
    let binding = read_binding(&paths)?;
    let state = app.state::<AccountsState>();
    identify_accounts_at(&paths, &binding, &state, &request).await
}

fn validate_catalog_item(account: &Catalog, allow_empty: bool) -> Result<(), Code> {
    if account.connection_ref.is_empty() {
        if !allow_empty {
            return Err(Code::Protocol);
        }
    } else if !opaque(&account.connection_ref, 256) {
        return Err(Code::Protocol);
    }
    if account.label.is_empty() {
        if !allow_empty {
            return Err(Code::Protocol);
        }
    } else if !text(&account.label, 128) {
        return Err(Code::Protocol);
    }
    if !matches!(
        account.method.as_str(),
        "chatgpt-token-sharing" | "chatgpt-browser" | "chatgpt-headless" | "unknown"
    ) || !matches!(
        account.status.as_str(),
        "unknown" | "available" | "needs_auth" | "unavailable"
    ) || account.models.len() > MAX_MODELS
    {
        return Err(Code::Protocol);
    }
    let mut models = BTreeSet::new();
    for model in &account.models {
        let mut capabilities = BTreeSet::new();
        if !model_token(&model.id)
            || model
                .label
                .as_deref()
                .is_some_and(|label| !text(label, 128))
            || model.capabilities.len() > 8
            || model
                .capabilities
                .iter()
                .any(|capability| !capability_token(capability))
            || model
                .capabilities
                .iter()
                .any(|capability| !capabilities.insert(capability.clone()))
            || !models.insert(model.id.clone())
        {
            return Err(Code::Protocol);
        }
    }
    Ok(())
}

fn endpoint_token(value: &str) -> bool {
    !value.is_empty()
        && value.len() <= 32
        && value.bytes().next().is_some_and(|b| b.is_ascii_lowercase())
        && value
            .bytes()
            .all(|b| b.is_ascii_lowercase() || b.is_ascii_digit() || matches!(b, b'_' | b'-'))
}

fn provider_token(value: &str) -> bool {
    !value.is_empty()
        && value.len() <= 64
        && value
            .bytes()
            .next()
            .is_some_and(|b| b.is_ascii_lowercase() || b.is_ascii_digit())
        && value.bytes().all(|b| {
            b.is_ascii_lowercase() || b.is_ascii_digit() || matches!(b, b'.' | b'_' | b'-')
        })
}

fn hex64(value: &str) -> bool {
    value.len() == 64
        && value
            .bytes()
            .all(|b| b.is_ascii_digit() || (b'a'..=b'f').contains(&b))
}

fn validate_target(target: &ManagedTarget) -> Result<(), Code> {
    match target {
        ManagedTarget::Api {
            endpoint,
            provider,
            model,
            config_revision,
        } => {
            if !endpoint_token(endpoint)
                || !provider_token(provider)
                || !model_token(model)
                || !hex64(config_revision)
            {
                return Err(Code::InvalidRequest);
            }
        }
        ManagedTarget::Subscription {
            connection_ref,
            model,
        } => {
            if !opaque(connection_ref, 256) || !model_token(model) {
                return Err(Code::InvalidRequest);
            }
        }
    }
    Ok(())
}

fn validate_scope(scope: &ScopeProjection) -> Result<(), Code> {
    let location = normalize_location(&scope.location).map_err(|_| Code::Protocol)?;
    if !valid_scope_id(&scope.scope_id)
        || !text(&scope.instance_id, 256)
        || location != scope.location
        || !decimal(&scope.epoch)
        || !decimal(&scope.selection_revision)
        || scope
            .catalog_revision
            .as_deref()
            .is_some_and(|revision| !decimal(revision))
        || !matches!(scope.status.as_str(), "active" | "expired" | "revoked")
        || scope.capabilities.allocation_supported
        || scope.capabilities.automatic_retry
        || scope.catalog.len() > 64
    {
        return Err(Code::Protocol);
    }
    let mut refs = BTreeSet::new();
    for item in &scope.catalog {
        validate_catalog_item(item, true)?;
        if !item.connection_ref.is_empty() && !refs.insert(item.connection_ref.clone()) {
            return Err(Code::Protocol);
        }
    }
    if let Some(pending) = &scope.pending {
        if !decimal(&pending.selection_revision) || parse_rfc3339_utc(&pending.set_at).is_err() {
            return Err(Code::Protocol);
        }
        validate_target(&pending.target)?;
    }
    if let Some(current) = &scope.current {
        if !binding_id(&current.binding_id)
            || !hex64(&current.session_hash)
            || !hex64(&current.human_root_hash)
            || !decimal(&current.selection_revision)
            || parse_rfc3339_utc(&current.claimed_at).is_err()
            || parse_rfc3339_utc(&current.expires_at).is_err()
        {
            return Err(Code::Protocol);
        }
        validate_target(&current.target)?;
    }
    Ok(())
}

async fn control_json(
    store: &SettingsStore,
    method: reqwest::Method,
    path: &str,
    body: Option<Vec<u8>>,
) -> Result<Value, CommandError> {
    #[cfg(debug_assertions)]
    if let Ok(transport) = managed_probe::FIXTURE_CORE
        .try_with(|fixture| fixture.exchange(&method, path, body.as_deref()))
    {
        let (status, raw) = transport.map_err(CommandError::from)?;
        return decode_control_json(status, &raw);
    }
    let paths = store.core_paths().map_err(CommandError::from)?;
    let addr = paths.control_addr().map_err(CommandError::from)?;
    let token = paths.read_token().map_err(CommandError::from)?;
    let mut request = services::http()
        .map_err(CommandError::from)?
        .request(method, format!("http://{addr}{path}"))
        .header(
            reqwest::header::AUTHORIZATION,
            token.authorization().map_err(CommandError::from)?,
        )
        .header(reqwest::header::ACCEPT, "application/json")
        .timeout(std::time::Duration::from_secs(5));
    if let Some(body) = body {
        request = request
            .header(reqwest::header::CONTENT_TYPE, "application/json")
            .body(body);
    }
    let mut response = request.send().await.map_err(|error| {
        if error.is_timeout() {
            CommandError::from(Code::Timeout)
        } else {
            CommandError::from(Code::ConnectFailed)
        }
    })?;
    let status = response.status();
    let mut raw = Vec::new();
    while let Some(chunk) = response
        .chunk()
        .await
        .map_err(|_| CommandError::from(Code::Io))?
    {
        if raw.len() + chunk.len() > 2 * 1024 * 1024 {
            return Err(Code::TooLarge.into());
        }
        raw.extend_from_slice(&chunk);
    }
    decode_control_json(status, &raw)
}

fn decode_control_json(status: reqwest::StatusCode, raw: &[u8]) -> Result<Value, CommandError> {
    if !crate::manager::no_duplicate_keys(raw) {
        return Err(Code::Protocol.into());
    }
    if !status.is_success() {
        if let Ok(envelope) = serde_json::from_slice::<ErrorEnvelope>(raw) {
            return Err(CommandError::new(envelope.error.code));
        }
        return Err(Code::ConnectFailed.into());
    }
    serde_json::from_slice(raw).map_err(|_| Code::Protocol.into())
}

fn validate_pair_result(
    result: &PairResultWire,
    request: &PairRequest,
    location: &str,
    epoch: &str,
) -> Result<(), Code> {
    validate_scope(&result.scope)?;
    if result.scope.status != "active"
        || result.scope.instance_id != request.instance_id
        || result.scope.location != location
        || result.scope.epoch != epoch
        || result.capability.len() < 32
        || result.capability.len() > 128
        || !result
            .capability
            .bytes()
            .all(|b| b.is_ascii_alphanumeric() || b == b'-' || b == b'_')
        || result.expires_at.len() != 20
        || !result.expires_at.ends_with('Z')
        || parse_rfc3339_utc(&result.expires_at).is_err()
    {
        return Err(Code::Protocol);
    }
    Ok(())
}

fn write_scope_secrets(
    store: &SettingsStore,
    scope_paths: &ScopePaths,
    result: &PairResultWire,
    request: &PairRequest,
    location: &str,
    epoch: &str,
) -> Result<(), Code> {
    let addr = managed_control_addr(store)?;
    let directory = scope_paths.create_root()?;
    let capability = serde_json::to_vec(&serde_json::json!({
        "version": 1,
        "scope_id": result.scope.scope_id,
        "instance_id": request.instance_id,
        "location": location,
        "epoch": epoch,
        "core_url": format!("http://{addr}"),
        "capability": result.capability,
        "expires_at": result.expires_at,
    }))
    .map_err(|_| Code::Io)?;
    write_private_at(&directory, "capability.json", &capability)?;
    let binding = ManagedBinding {
        version: 1,
        scope_id: result.scope.scope_id.clone(),
        instance_id: request.instance_id.clone(),
        location: location.into(),
        epoch: epoch.into(),
    };
    if let Err(error) = write_binding(scope_paths, &binding) {
        let _ = remove_scope_files(scope_paths);
        return Err(error);
    }
    Ok(())
}

fn managed_control_addr(store: &SettingsStore) -> Result<String, Code> {
    #[cfg(debug_assertions)]
    if let Ok(addr) = managed_probe::FIXTURE_CORE.try_with(|fixture| fixture.control_addr()) {
        return addr;
    }
    store.core_paths()?.control_addr()
}

fn remove_scope_files(paths: &ScopePaths) -> Result<(), Code> {
    let directory = match paths.open_root() {
        Ok(directory) => directory,
        Err(_) => return Ok(()),
    };
    for name in [
        "capability.json",
        "binding.json",
        "rendezvous.json",
        "unsupported.json",
    ] {
        if let Ok(name) = super::cname(name.as_ref()) {
            unsafe {
                libc::unlinkat(directory.file.as_raw_fd(), name.as_ptr(), 0);
            }
        }
    }
    let Some(scope) = paths.root.file_name().and_then(|name| name.to_str()) else {
        return Ok(());
    };
    let Some(parent_path) = paths.root.parent() else {
        return Ok(());
    };
    let parent = Directory::open(parent_path)?;
    if !parent.missing.is_empty() {
        return Ok(());
    }
    let name = super::cname(scope.as_ref())?;
    unsafe {
        libc::unlinkat(parent.file.as_raw_fd(), name.as_ptr(), libc::AT_REMOVEDIR);
    }
    Ok(())
}

async fn list_scopes_at(store: &SettingsStore) -> Result<ScopeList, CommandError> {
    let value = control_json(
        store,
        reqwest::Method::GET,
        "/api/v3/opencode-managed/scopes",
        None,
    )
    .await?;
    let list: ScopeList =
        serde_json::from_value(value).map_err(|_| CommandError::from(Code::Protocol))?;
    if list.scopes.len() > 32 {
        return Err(Code::TooLarge.into());
    }
    let mut scope_ids = BTreeSet::new();
    for scope in &list.scopes {
        validate_scope(scope).map_err(CommandError::from)?;
        if !scope_ids.insert(scope.scope_id.clone()) {
            return Err(Code::Protocol.into());
        }
    }
    Ok(list)
}

#[tauri::command]
pub async fn managed_scopes_list(app: tauri::AppHandle) -> Result<ScopeList, CommandError> {
    let store = app.state::<Arc<SettingsStore>>();
    list_scopes_at(&store).await
}

/// One pairing command retries a Core scope conflict only after re-reading every
/// known epoch. Three rounds cover a concurrent pair and a stale list read; a
/// persistent conflict is returned instead of retrying another random epoch.
const PAIR_EPOCH_ATTEMPTS: usize = 3;

/// Highest epoch Native itself approved for this exact identity, read from its
/// private per-scope bindings. Bindings survive a Core restart and a replaced or
/// revoked scope, so the next pairing stays above the last value Native saw.
/// A present but unreadable binding is a hard error: guessing a lower epoch
/// would silently break monotonicity.
fn native_max_epoch(
    paths: &ManagedPaths,
    instance_id: &str,
    location: &str,
) -> Result<Option<String>, Code> {
    let scopes = Directory::open(&paths.root.join("scopes"))?;
    if !scopes.missing.is_empty() {
        return Ok(None);
    }
    verify_private_root(&scopes)?;
    let mut max = None;
    for entry in fs::read_dir(&scopes.path).map_err(|_| Code::Io)? {
        let entry = entry.map_err(|_| Code::Io)?;
        let name = entry.file_name();
        let Some(name) = name.to_str() else { continue };
        if !valid_scope_id(name) || !entry.file_type().map_err(|_| Code::Io)?.is_dir() {
            continue;
        }
        let scope = paths.scope(name)?;
        match fs::symlink_metadata(&scope.binding) {
            Err(error) if error.kind() == std::io::ErrorKind::NotFound => continue,
            Err(_) => return Err(Code::Io),
            Ok(_) => {}
        }
        let binding = read_binding(&scope)?;
        if binding.instance_id == instance_id && binding.location == location {
            max = higher_epoch(max, &binding.epoch);
        }
    }
    Ok(max)
}

fn higher_epoch(current: Option<String>, candidate: &str) -> Option<String> {
    match current {
        Some(current) if compare_decimal(&current, candidate).is_ge() => Some(current),
        _ => Some(candidate.to_owned()),
    }
}

fn compare_decimal(left: &str, right: &str) -> std::cmp::Ordering {
    // Both values are canonical non-negative decimals, so width then
    // lexicographic order is numeric order without a fixed-width conversion.
    left.len().cmp(&right.len()).then_with(|| left.cmp(right))
}

/// Advances a canonical decimal epoch without converting it to a fixed-width
/// integer. The wire contract allows at most 19 digits, so an exhausted value is
/// an explicit conflict rather than a wrap, truncation or JS-number rounding.
fn increment_decimal(value: &str) -> Result<String, Code> {
    let mut digits = value.as_bytes().to_vec();
    for digit in digits.iter_mut().rev() {
        if *digit < b'9' {
            *digit += 1;
            return String::from_utf8(digits).map_err(|_| Code::Protocol);
        }
        *digit = b'0';
    }
    if digits.len() >= 19 {
        return Err(Code::OpencodeConflict);
    }
    digits.insert(0, b'1');
    String::from_utf8(digits).map_err(|_| Code::Protocol)
}

fn next_epoch(current: Option<String>) -> Result<String, Code> {
    match current {
        Some(current) => increment_decimal(&current),
        None => random_epoch(),
    }
}

async fn pair_epoch(
    store: &SettingsStore,
    instance_id: &str,
    location: &str,
) -> Result<String, CommandError> {
    let mut max = native_max_epoch(&ManagedPaths::from_store(store), instance_id, location)
        .map_err(CommandError::from)?;
    // Read every Core scope for this identity regardless of its status. The
    // Core is authoritative while it remembers the scope; the private binding
    // above keeps the last approved epoch across a restart or revoke.
    for scope in list_scopes_at(store).await?.scopes {
        if scope.instance_id == instance_id && scope.location == location {
            max = higher_epoch(max, &scope.epoch);
        }
    }
    next_epoch(max).map_err(CommandError::from)
}

async fn pair_at(store: &SettingsStore, request: PairRequest) -> Result<PairReceipt, CommandError> {
    // The plugin may not be loaded before the first pairing. Native owns the
    // epoch, seeds it randomly once, and then advances strictly above every
    // epoch it can prove for the same instance/location.
    if !text(&request.instance_id, 256) {
        return Err(Code::InvalidRequest.into());
    }
    let location = normalize_location(&request.location).map_err(CommandError::from)?;
    let mut attempt = 0;
    loop {
        attempt += 1;
        let epoch = pair_epoch(store, &request.instance_id, &location).await?;
        match pair_at_with_epoch(store, request.clone(), epoch).await {
            Ok(receipt) => return Ok(receipt),
            Err(error) => {
                if attempt >= PAIR_EPOCH_ATTEMPTS || error != CommandError::new("scope_conflict") {
                    return Err(error);
                }
            }
        }
    }
}

async fn pair_at_with_epoch(
    store: &SettingsStore,
    request: PairRequest,
    epoch: String,
) -> Result<PairReceipt, CommandError> {
    if !text(&request.instance_id, 256) || !decimal(&epoch) {
        return Err(Code::InvalidRequest.into());
    }
    let location = normalize_location(&request.location).map_err(CommandError::from)?;
    let body = serde_json::to_vec(&serde_json::json!({
        "instance_id": request.instance_id,
        "location": location,
        "epoch": epoch,
    }))
    .map_err(|_| CommandError::from(Code::InvalidRequest))?;
    let value = control_json(
        store,
        reqwest::Method::POST,
        "/api/v3/opencode-managed/scopes",
        Some(body),
    )
    .await?;
    let result: PairResultWire =
        serde_json::from_value(value).map_err(|_| CommandError::from(Code::Protocol))?;
    validate_pair_result(&result, &request, &location, &epoch).map_err(CommandError::from)?;
    let scope_paths = ManagedPaths::from_store(store)
        .scope(&result.scope.scope_id)
        .map_err(CommandError::from)?;
    if let Err(error) =
        write_scope_secrets(store, &scope_paths, &result, &request, &location, &epoch)
    {
        let _ = control_json(
            store,
            reqwest::Method::DELETE,
            &format!("/api/v3/opencode-managed/scopes/{}", result.scope.scope_id),
            None,
        )
        .await;
        return Err(CommandError::from(error));
    }
    Ok(PairReceipt {
        scope: result.scope,
        expires_at: result.expires_at,
    })
}

#[tauri::command]
pub async fn managed_scope_pair(
    app: tauri::AppHandle,
    request: PairRequest,
) -> Result<PairReceipt, CommandError> {
    let store = app.state::<Arc<SettingsStore>>();
    pair_at(&store, request).await
}

async fn get_scope_at(
    store: &SettingsStore,
    scope_id: &str,
) -> Result<ScopeProjection, CommandError> {
    if !valid_scope_id(scope_id) {
        return Err(Code::InvalidRequest.into());
    }
    let value = control_json(
        store,
        reqwest::Method::GET,
        &format!("/api/v3/opencode-managed/scopes/{scope_id}"),
        None,
    )
    .await?;
    let scope: ScopeProjection =
        serde_json::from_value(value).map_err(|_| CommandError::from(Code::Protocol))?;
    validate_scope(&scope).map_err(CommandError::from)?;
    Ok(scope)
}

#[tauri::command]
pub async fn managed_scope_get(
    app: tauri::AppHandle,
    scope_id: String,
) -> Result<ScopeProjection, CommandError> {
    let store = app.state::<Arc<SettingsStore>>();
    get_scope_at(&store, &scope_id).await
}

async fn select_scope_at(
    store: &SettingsStore,
    scope_id: &str,
    request: SelectionRequest,
) -> Result<ScopeProjection, CommandError> {
    if !valid_scope_id(scope_id) || !decimal(&request.selection_revision) {
        return Err(Code::InvalidRequest.into());
    }
    validate_target(&request.target).map_err(CommandError::from)?;
    let body =
        serde_json::to_vec(&request).map_err(|_| CommandError::from(Code::InvalidRequest))?;
    let value = control_json(
        store,
        reqwest::Method::POST,
        &format!("/api/v3/opencode-managed/scopes/{scope_id}/selection"),
        Some(body),
    )
    .await?;
    let scope: ScopeProjection =
        serde_json::from_value(value).map_err(|_| CommandError::from(Code::Protocol))?;
    validate_scope(&scope).map_err(CommandError::from)?;
    Ok(scope)
}

#[tauri::command]
pub async fn managed_scope_select(
    app: tauri::AppHandle,
    scope_id: String,
    request: SelectionRequest,
) -> Result<ScopeProjection, CommandError> {
    let store = app.state::<Arc<SettingsStore>>();
    select_scope_at(&store, &scope_id, request).await
}

async fn revoke_scope_at(
    store: &SettingsStore,
    scope_id: &str,
) -> Result<RevokeResult, CommandError> {
    if !valid_scope_id(scope_id) {
        return Err(Code::InvalidRequest.into());
    }
    let value = control_json(
        store,
        reqwest::Method::DELETE,
        &format!("/api/v3/opencode-managed/scopes/{scope_id}"),
        None,
    )
    .await?;
    let result: RevokeResult =
        serde_json::from_value(value).map_err(|_| CommandError::from(Code::Protocol))?;
    if result.revoked {
        if let Ok(scope_paths) = ManagedPaths::from_store(store).scope(scope_id) {
            let _ = remove_scope_files(&scope_paths);
        }
    }
    Ok(result)
}

#[tauri::command]
pub async fn managed_scope_revoke(
    app: tauri::AppHandle,
    scope_id: String,
) -> Result<RevokeResult, CommandError> {
    let store = app.state::<Arc<SettingsStore>>();
    revoke_scope_at(&store, &scope_id).await
}

async fn rpc(
    rendezvous: &Rendezvous,
    nonce: &str,
    action: &str,
    body: &[u8],
) -> Result<RpcResponse, Code> {
    let body_hash = hex(&crate::manager::hash::sha256_bytes(body));
    let key = URL_SAFE_NO_PAD
        .decode(&rendezvous.rpc_key)
        .map_err(|_| Code::Protocol)?;
    let canonical = request_canonical(rendezvous, nonce, action, &body_hash);
    let mac = URL_SAFE_NO_PAD.encode(hmac_sha256(&key, &canonical));
    let url = format!("http://127.0.0.1:{}{}", rendezvous.port, RPC_PATH);
    let mut response = services::http()?
        .post(url)
        .header(reqwest::header::CONTENT_TYPE, "application/json")
        .header(RPC_VERSION_HEADER, "1")
        .header(RPC_NONCE_HEADER, nonce)
        .header(RPC_MAC_HEADER, mac)
        .body(body.to_vec())
        .send()
        .await
        .map_err(|error| {
            if error.is_timeout() {
                Code::Timeout
            } else {
                Code::ConnectFailed
            }
        })?;
    let status = response.status();
    let response_mac = response
        .headers()
        .get(RPC_MAC_HEADER)
        .and_then(|value| value.to_str().ok())
        .ok_or(Code::Protocol)?
        .to_owned();
    let content_type = response
        .headers()
        .get(reqwest::header::CONTENT_TYPE)
        .and_then(|value| value.to_str().ok())
        .unwrap_or_default()
        .to_ascii_lowercase();
    if !content_type.starts_with("application/json") {
        return Err(Code::Protocol);
    }
    let mut raw = Vec::new();
    while let Some(chunk) = response.chunk().await.map_err(|_| Code::Io)? {
        if raw.len() + chunk.len() > MAX_RPC_BODY {
            return Err(Code::TooLarge);
        }
        raw.extend_from_slice(&chunk);
    }
    let expected = response_canonical(
        rendezvous,
        nonce,
        action,
        &hex(&crate::manager::hash::sha256_bytes(&raw)),
        status.as_u16(),
    );
    let expected_mac = URL_SAFE_NO_PAD.encode(hmac_sha256(&key, &expected));
    if !constant_time_equal(response_mac.as_bytes(), expected_mac.as_bytes()) {
        return Err(Code::Protocol);
    }
    if status != reqwest::StatusCode::OK {
        return Err(Code::ConnectFailed);
    }
    if !crate::manager::no_duplicate_keys(&raw) {
        return Err(Code::Protocol);
    }
    let response: RpcResponse = serde_json::from_slice(&raw).map_err(|_| Code::Protocol)?;
    if response.version != 1 || response.action != action {
        return Err(Code::Protocol);
    }
    Ok(response)
}

fn validate_catalog(response: RpcResponse) -> Result<Vec<Catalog>, Code> {
    if response.catalog.len() > MAX_ACCOUNTS {
        return Err(Code::TooLarge);
    }
    let mut refs = BTreeSet::new();
    for account in &response.catalog {
        validate_catalog_item(account, false)?;
        if !refs.insert(account.connection_ref.clone()) {
            return Err(Code::Protocol);
        }
    }
    Ok(response.catalog)
}

fn request_canonical(
    rendezvous: &Rendezvous,
    nonce: &str,
    action: &str,
    body_hash: &str,
) -> Vec<u8> {
    canonical(&[
        RPC_DOMAIN,
        "request",
        "POST",
        RPC_PATH,
        "application/json",
        &rendezvous.scope_id,
        &rendezvous.instance_id,
        &rendezvous.location,
        &rendezvous.pairing_epoch,
        &rendezvous.bridge_epoch,
        &rendezvous.port.to_string(),
        nonce,
        action,
        body_hash,
    ])
}

fn response_canonical(
    rendezvous: &Rendezvous,
    nonce: &str,
    action: &str,
    body_hash: &str,
    status: u16,
) -> Vec<u8> {
    canonical(&[
        RPC_DOMAIN,
        "response",
        "POST",
        RPC_PATH,
        "application/json",
        &rendezvous.scope_id,
        &rendezvous.instance_id,
        &rendezvous.location,
        &rendezvous.pairing_epoch,
        &rendezvous.bridge_epoch,
        &rendezvous.port.to_string(),
        nonce,
        action,
        body_hash,
        &status.to_string(),
    ])
}

fn canonical(fields: &[&str]) -> Vec<u8> {
    let mut out = Vec::new();
    for field in fields {
        out.extend_from_slice(&(field.len() as u32).to_be_bytes());
        out.extend_from_slice(field.as_bytes());
    }
    out
}

fn hmac_sha256(key: &[u8], data: &[u8]) -> [u8; 32] {
    let mut block = [0u8; 64];
    if key.len() > block.len() {
        block[..32].copy_from_slice(&crate::manager::hash::sha256_bytes(key));
    } else {
        block[..key.len()].copy_from_slice(key);
    }
    let mut inner = Vec::with_capacity(64 + data.len());
    inner.extend(block.iter().map(|byte| byte ^ 0x36));
    inner.extend_from_slice(data);
    let inner = crate::manager::hash::sha256_bytes(&inner);
    let mut outer = Vec::with_capacity(64 + inner.len());
    outer.extend(block.iter().map(|byte| byte ^ 0x5c));
    outer.extend_from_slice(&inner);
    crate::manager::hash::sha256_bytes(&outer)
}

fn hex(bytes: &[u8]) -> String {
    bytes.iter().map(|byte| format!("{byte:02x}")).collect()
}

fn constant_time_equal(left: &[u8], right: &[u8]) -> bool {
    if left.len() != right.len() {
        return false;
    }
    let mut difference = 0u8;
    for (left, right) in left.iter().zip(right) {
        difference |= left ^ right;
    }
    difference == 0
}

fn random_nonce() -> Result<String, Code> {
    let mut raw = [0u8; 16];
    File::open("/dev/urandom")
        .and_then(|mut file| file.read_exact(&mut raw))
        .map_err(|_| Code::Io)?;
    Ok(URL_SAFE_NO_PAD.encode(raw))
}

fn random_epoch() -> Result<String, Code> {
    let mut raw = [0u8; 8];
    File::open("/dev/urandom")
        .and_then(|mut file| file.read_exact(&mut raw))
        .map_err(|_| Code::Io)?;
    let value = u64::from_be_bytes(raw) & 0x7fff_ffff_ffff_ffff;
    Ok(if value == 0 { 1 } else { value }.to_string())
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

    fn fixture_store() -> (tempfile::TempDir, Arc<SettingsStore>) {
        let root = tempfile::tempdir().unwrap();
        let home = root.path().join("home");
        let config = root.path().join("config");
        for dir in [&home, &config] {
            fs::create_dir_all(dir).unwrap();
        }
        (
            root,
            Arc::new(SettingsStore::new(home, config, Arc::new(Idle))),
        )
    }

    fn target(path: PathBuf) -> Target {
        Target {
            path,
            is_default: false,
            chosen: true,
            missing: false,
            generation: "1".into(),
        }
    }

    fn raw_file(root: &Path) -> PathBuf {
        root.join("opencode.jsonc")
    }

    #[test]
    fn shared_rpc_fixture_matches_native_canonicalization() {
        let raw = include_str!("../../../../../tests/fixtures/managed-switch-rpc.json");
        let fixture: Value = serde_json::from_str(raw).unwrap();
        let key = URL_SAFE_NO_PAD
            .decode(fixture["rpc_key_b64url"].as_str().unwrap())
            .unwrap();
        let rendezvous: Rendezvous = serde_json::from_value(fixture["rendezvous"].clone()).unwrap();
        for (name, action) in [("list", "listAccounts"), ("identify", "identifyAccounts")] {
            let item = &fixture[name];
            let nonce = item["nonce"].as_str().unwrap();
            let body = item["body"].as_str().unwrap().as_bytes();
            let body_hash = hex(&crate::manager::hash::sha256_bytes(body));
            assert_eq!(body_hash, item["body_sha256"]);
            let canonical = request_canonical(&rendezvous, nonce, action, &body_hash);
            assert_eq!(hex(&canonical), item["canonical_hex"]);
            assert_eq!(
                URL_SAFE_NO_PAD.encode(hmac_sha256(&key, &canonical)),
                item["mac_b64url"]
            );
            let response_body = item["response_body"].as_str().unwrap().as_bytes();
            let response_hash = hex(&crate::manager::hash::sha256_bytes(response_body));
            assert_eq!(response_hash, item["response_body_sha256"]);
            let response_canonical =
                response_canonical(&rendezvous, nonce, action, &response_hash, 200);
            assert_eq!(hex(&response_canonical), item["response_canonical_hex"]);
            assert_eq!(
                URL_SAFE_NO_PAD.encode(hmac_sha256(&key, &response_canonical)),
                item["response_mac_b64url"]
            );
            let response: RpcResponse =
                serde_json::from_str(item["response_body"].as_str().unwrap()).unwrap();
            assert_eq!(response.action, action);
            validate_catalog(response).unwrap();
        }
    }

    #[test]
    fn command_error_serializes_the_stable_code_string() {
        assert_eq!(
            serde_json::to_string(&CommandError::from(Code::OpencodeConflict)).unwrap(),
            "\"opencode_conflict\""
        );
        assert_eq!(
            serde_json::to_string(&CommandError::new("selection_conflict")).unwrap(),
            "\"selection_conflict\""
        );
        assert_eq!(
            serde_json::to_string(&CommandError::new("Bad Code")).unwrap(),
            "\"protocol\""
        );
    }

    #[test]
    fn sha256_and_hmac_match_standard_vectors() {
        assert_eq!(
            hex(&crate::manager::hash::sha256_bytes(b"abc")),
            "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad"
        );
        let key = b"key";
        let data = b"The quick brown fox jumps over the lazy dog";
        assert_eq!(
            URL_SAFE_NO_PAD.encode(hmac_sha256(key, data)),
            "97yD9DBThCSxMpjmqm-xQ-9NWaFJRhdZl0edvC0aPNg"
        );
    }

    #[test]
    fn rfc3339_parser_accepts_utc_and_rejects_expired_or_invalid() {
        assert_eq!(parse_rfc3339_utc("1970-01-01T00:00:00Z").unwrap(), 0);
        assert_eq!(
            parse_rfc3339_utc("2026-11-16T12:34:56Z").unwrap(),
            1_794_832_496
        );
        assert!(parse_rfc3339_utc("2026-11-16T12:34:56.123Z").is_ok());
        for invalid in [
            "2026-11-16T12:34:56",
            "2026-13-16T12:34:56Z",
            "2026-02-30T12:34:56Z",
            "2026-11-16T24:00:00Z",
            "2026-11-16 12:34:56Z",
        ] {
            assert!(parse_rfc3339_utc(invalid).is_err(), "{invalid}");
        }
    }

    #[test]
    fn location_normalization_is_lexical_and_rejects_traversal() {
        assert_eq!(normalize_location("/a/b").unwrap(), "/a/b");
        assert_eq!(normalize_location("/a/b/").unwrap(), "/a/b");
        assert_eq!(normalize_location("/").unwrap(), "/");
        for invalid in ["relative", "/a/../b", "/a/./b", "", "/a\0b"] {
            assert!(normalize_location(invalid).is_err(), "{invalid}");
        }
    }

    #[test]
    fn preview_preserves_comments_unrelated_providers_plugins_and_chat() {
        let (root, store) = fixture_store();
        let (paths, binding) = fixture_binding(root.path());
        let resource = fixture_resource(root.path());
        let path = raw_file(root.path());
        let original = br#"{
 // keep root comment
 "provider": {"local-router": {"npm": "@ai-sdk/openai-compatible", "options": {"baseURL": "http://127.0.0.1:1/v1"}}},
 "providers": {
   "local-router": {
     "package": "@opencode/ai/providers/openai-compatible",
     "settings": {"baseURL": "http://127.0.0.1:1/v1", "apiKey": "{file:/synthetic/data-token}"},
     "models": {"build": {}}
   },
   "other": {"package": "other", "settings": {"apiKey": "SECRET_SENTINEL"}}
 },
 "plugins": [
   // keep existing plugin
   {"package": "/synthetic/existing", "options": {"keep": true}}
 ],
 "unknownRoot": "KEEP"
}
"#;
        fs::write(&path, original).unwrap();
        let target = target(path.clone());
        let (prepared, lines) = preview_at(&store, &target, &paths, &binding, &resource).unwrap();
        let text = String::from_utf8(prepared.next.clone()).unwrap();
        for keep in [
            "// keep root comment",
            "// keep existing plugin",
            r#""unknownRoot": "KEEP""#,
            r#""other": {"package": "other", "settings": {"apiKey": "SECRET_SENTINEL"}}"#,
            r#""package": "@opencode/ai/providers/openai-compatible""#,
            r#""keep": true"#,
        ] {
            assert!(text.contains(keep), "missing {keep}: {text}");
        }
        let parsed: Value = document::parse(&prepared.next, document::Format::Jsonc)
            .unwrap()
            .value;
        assert_eq!(parsed["model"], MANAGED_MODEL_REF);
        assert_eq!(
            parsed["providers"][MANAGED_PROVIDER_ID]["models"][MANAGED_MODEL_ID]["name"],
            "Managed Responses"
        );
        assert_eq!(
            parsed["providers"][MANAGED_PROVIDER_ID]["package"],
            file_url(&resource.provider).unwrap()
        );
        assert_eq!(
            parsed["plugins"].as_array().unwrap().len(),
            2,
            "managed plugin must be appended once"
        );
        assert_eq!(
            parsed["plugins"][1]["package"],
            file_url(&resource.directory).unwrap()
        );
        assert_eq!(
            parsed["plugins"][1]["options"],
            plugin_value(&file_url(&resource.directory).unwrap(), &binding, &paths)["options"]
        );
        assert_eq!(
            parsed["providers"][MANAGED_PROVIDER_ID]["settings"]["capabilityFile"],
            paths.capability.to_string_lossy().as_ref()
        );
        assert_eq!(
            parsed["providers"][MANAGED_PROVIDER_ID]["settings"]["pairingRoot"],
            paths.root.to_string_lossy().as_ref()
        );
        let preview = lines.join("\n");
        for private in [
            "0123456789abcdef",
            "opencode-fixture",
            "/synthetic/workspace",
            "capability.json",
            "SECRET_SENTINEL",
        ] {
            assert!(
                !preview.contains(private),
                "preview leaked {private}: {preview}"
            );
        }
    }

    #[test]
    fn preview_can_create_a_new_managed_configuration() {
        let (root, store) = fixture_store();
        let (paths, binding) = fixture_binding(root.path());
        let resource = fixture_resource(root.path());
        let path = root.path().join("new.jsonc");
        let target = target(path.clone());
        let (prepared, _) = preview_at(&store, &target, &paths, &binding, &resource).unwrap();
        let parsed: Value = document::parse(&prepared.next, document::Format::Jsonc)
            .unwrap()
            .value;
        assert_eq!(parsed["model"], MANAGED_MODEL_REF);
        assert_eq!(
            parsed["providers"][MANAGED_PROVIDER_ID]["settings"]["scope"]["epoch"],
            "1"
        );
        assert_eq!(parsed["plugins"].as_array().unwrap().len(), 1);
        write_prepared(&store, &prepared).unwrap();
        assert_eq!(fs::metadata(&path).unwrap().mode() & 0o777, 0o600);
    }

    #[test]
    fn managed_plugin_package_is_the_resource_directory_and_preview_matches_actual() {
        let (root, store) = fixture_store();
        let (paths, binding) = fixture_binding(root.path());
        let resource = fixture_resource(root.path());
        let path = raw_file(root.path());
        let target = target(path.clone());
        let (prepared, _) = preview_at(&store, &target, &paths, &binding, &resource).unwrap();
        let preview: Value = document::parse(&prepared.next, document::Format::Jsonc)
            .unwrap()
            .value;

        let package = preview["plugins"][0]["package"].as_str().unwrap();
        let package_url = reqwest::Url::parse(package).unwrap();
        assert_eq!(
            package_url.to_file_path().unwrap(),
            resource.directory,
            "plugin package must be the resource package directory"
        );
        assert_ne!(package_url.to_file_path().unwrap(), resource.index);
        assert!(!package.ends_with("/index.mjs"));

        let expected_options = serde_json::json!({
            "pairing_root": paths.root.to_string_lossy(),
            "capability_file": paths.capability.to_string_lossy(),
            "scope_id": &binding.scope_id,
            "instance_id": &binding.instance_id,
            "location": &binding.location,
            "epoch": &binding.epoch,
        });
        assert_eq!(preview["plugins"][0]["options"], expected_options);

        let provider = preview["providers"][MANAGED_PROVIDER_ID]["package"]
            .as_str()
            .unwrap();
        assert_eq!(
            reqwest::Url::parse(provider)
                .unwrap()
                .to_file_path()
                .unwrap(),
            resource.provider
        );
        assert_eq!(
            preview["providers"][MANAGED_PROVIDER_ID]["settings"]["capabilityFile"],
            paths.capability.to_string_lossy().as_ref()
        );
        assert_eq!(
            preview["providers"][MANAGED_PROVIDER_ID]["settings"]["pairingRoot"],
            paths.root.to_string_lossy().as_ref()
        );

        write_prepared(&store, &prepared).unwrap();
        let actual_raw = fs::read(&path).unwrap();
        assert_eq!(actual_raw, prepared.next);
        let actual: Value = document::parse(&actual_raw, document::Format::Jsonc)
            .unwrap()
            .value;
        assert_eq!(actual, preview);
    }

    #[test]
    fn resource_bundle_requires_directory_manifest_and_provider_files() {
        let root = tempfile::tempdir().unwrap();
        let dir = root.path().join("resource");
        assert!(resource_bundle_at(&dir).is_err());
        fs::create_dir_all(&dir).unwrap();
        assert!(resource_bundle_at(&dir).is_err());

        fs::write(
            dir.join("package.json"),
            br#"{"name":"fixture","main":"./index.mjs"}"#,
        )
        .unwrap();
        assert!(resource_bundle_at(&dir).is_err());
        fs::write(dir.join("index.mjs"), b"export default {}\n").unwrap();
        assert!(resource_bundle_at(&dir).is_err());
        fs::write(dir.join("managed-provider.mjs"), b"export const x = 1\n").unwrap();
        assert!(resource_bundle_at(&dir).is_err());
        fs::write(dir.join("provider-entry.mjs"), b"export const x = 1\n").unwrap();
        for name in [
            "managed-provider-ai.mjs",
            "managed-provider-ai.json",
            "managed-provider-ai.LICENSE.txt",
        ] {
            assert!(resource_bundle_at(&dir).is_err(), "missing {name}");
            fs::write(dir.join(name), b"fixture\n").unwrap();
        }
        assert!(resource_bundle_at(&dir).is_ok());

        fs::write(dir.join("package.json"), br#"{"name":"fixture"}"#).unwrap();
        assert!(resource_bundle_at(&dir).is_err());
        fs::remove_file(dir.join("package.json")).unwrap();
        assert!(resource_bundle_at(&dir).is_err());
    }

    #[test]
    fn configured_recognizes_only_the_managed_package_urls() {
        let (root, _store) = fixture_store();
        let resource = fixture_resource(root.path());
        let mut value = serde_json::json!({
            "model": MANAGED_MODEL_REF,
            "providers": {"modelrouter-managed": {"models": {"modelresponses": {}}}},
            "plugins": [{"package": file_url(&resource.directory).unwrap()}]
        });
        assert!(configured(&value, &resource));
        value["plugins"][0]["package"] = Value::String(file_url(&resource.index).unwrap());
        assert!(configured(&value, &resource));
        value["plugins"][0]["package"] =
            Value::String("/synthetic/user-opencode-managed-switch".into());
        assert!(!configured(&value, &resource));
    }

    #[test]
    fn target_union_is_closed_and_api_revision_is_64_hex() {
        let invalid = format!(
            r#"{{"kind":"api","endpoint":"chat","provider":"local-router","model":"build","config_revision":"{}","connection_ref":"ref-a"}}"#,
            "a".repeat(64)
        );
        assert!(serde_json::from_str::<ManagedTarget>(&invalid).is_err());
        let api = ManagedTarget::Api {
            endpoint: "chat".into(),
            provider: "local-router".into(),
            model: "build".into(),
            config_revision: "a".repeat(64),
        };
        assert!(validate_target(&api).is_ok());
        let decimal = ManagedTarget::Api {
            endpoint: "chat".into(),
            provider: "local-router".into(),
            model: "build".into(),
            config_revision: "12".into(),
        };
        assert_eq!(validate_target(&decimal), Err(Code::InvalidRequest));
    }

    #[test]
    fn existing_managed_plugin_object_is_not_appended_twice() {
        let (root, store) = fixture_store();
        let (paths, binding) = fixture_binding(root.path());
        let resource = fixture_resource(root.path());
        let package = file_url(&resource.directory).unwrap();
        let plugin = plugin_value(&package, &binding, &paths);
        let path = raw_file(root.path());
        fs::write(
            &path,
            serde_json::to_vec(&serde_json::json!({
                "providers": {},
                "plugins": [plugin]
            }))
            .unwrap(),
        )
        .unwrap();
        let target = target(path.clone());
        let (prepared, _) = preview_at(&store, &target, &paths, &binding, &resource).unwrap();
        let parsed: Value = document::parse(&prepared.next, document::Format::Jsonc)
            .unwrap()
            .value;
        assert_eq!(parsed["plugins"].as_array().unwrap().len(), 1);
        write_prepared(&store, &prepared).unwrap();
        let (again, _) = preview_at(&store, &target, &paths, &binding, &resource).unwrap();
        let parsed: Value = document::parse(&again.next, document::Format::Jsonc)
            .unwrap()
            .value;
        assert_eq!(
            parsed["plugins"].as_array().unwrap().len(),
            1,
            "repeated preview/enable must not duplicate the managed entry"
        );

        // An unpublished Native build wrote the plugin file URL. With this
        // product's exact scope options it is the same managed entry.
        let legacy = file_url(&resource.index).unwrap();
        let legacy_plugin = plugin_value(&legacy, &binding, &paths);
        fs::write(
            &path,
            serde_json::to_vec(&serde_json::json!({
                "providers": {},
                "plugins": [legacy_plugin]
            }))
            .unwrap(),
        )
        .unwrap();
        let (legacy_preview, _) = preview_at(&store, &target, &paths, &binding, &resource).unwrap();
        let parsed: Value = document::parse(&legacy_preview.next, document::Format::Jsonc)
            .unwrap()
            .value;
        assert_eq!(parsed["plugins"].as_array().unwrap().len(), 1);
        assert_eq!(parsed["plugins"][0]["package"], legacy);

        fs::write(
            &path,
            serde_json::to_vec(&serde_json::json!({
                "providers": {},
                "plugins": [{"package": package, "options": {"keep": true}}]
            }))
            .unwrap(),
        )
        .unwrap();
        assert!(matches!(
            preview_at(&store, &target, &paths, &binding, &resource),
            Err(Code::OpencodeConflict)
        ));
        fs::write(
            &path,
            serde_json::to_vec(&serde_json::json!({
                "providers": {},
                "plugins": [{"package": legacy, "options": {"keep": true}}]
            }))
            .unwrap(),
        )
        .unwrap();
        assert!(matches!(
            preview_at(&store, &target, &paths, &binding, &resource),
            Err(Code::OpencodeConflict)
        ));
    }

    #[test]
    fn preview_then_write_is_identical_and_undo_only_reverts_managed_fields() {
        let (root, store) = fixture_store();
        let (paths, binding) = fixture_binding(root.path());
        let resource = fixture_resource(root.path());
        let path = raw_file(root.path());
        let original = br#"{
 // comment stays
 "model": "local-router/build",
 "providers": {
   "local-router": {"package": "@opencode/ai/providers/openai-compatible", "settings": {"baseURL": "http://127.0.0.1:1/v1"}, "models": {"build": {}}}
 },
 "plugins": [
   // keep plugin comment
   {"package": "/synthetic/existing"}
 ]
}
"#;
        fs::write(&path, original).unwrap();
        let target = target(path.clone());
        let (prepared, _) = preview_at(&store, &target, &paths, &binding, &resource).unwrap();
        let expected = prepared.next.clone();
        let undo_id = write_prepared(&store, &prepared).unwrap();
        assert_eq!(fs::read(&path).unwrap(), expected);
        let backups: Vec<_> = fs::read_dir(root.path())
            .unwrap()
            .map(|entry| entry.unwrap().path())
            .filter(|path| path.extension().is_some_and(|ext| ext == "bak"))
            .collect();
        assert_eq!(backups.len(), 1);
        assert_eq!(fs::read(&backups[0]).unwrap(), original);
        assert_eq!(fs::metadata(&backups[0]).unwrap().mode() & 0o777, 0o600);

        let changed = document::apply(
            &fs::read(&path).unwrap(),
            document::Format::Jsonc,
            &[document::FieldChange {
                path: vec!["unrelatedAfterEnable".into()],
                value: Some(Value::Bool(true)),
            }],
        )
        .unwrap();
        fs::write(&path, changed).unwrap();
        let (undo, _) = undo_preview_at(&store, &target, &binding.scope_id, &undo_id).unwrap();
        write_prepared(&store, &undo).unwrap();
        let restored = fs::read_to_string(&path).unwrap();
        assert!(restored.contains("// comment stays"));
        assert!(restored.contains("// keep plugin comment"));
        let restored_value: Value = document::parse(restored.as_bytes(), document::Format::Jsonc)
            .unwrap()
            .value;
        assert_eq!(restored_value["unrelatedAfterEnable"], true);
        assert!(restored.contains(r#""model": "local-router/build""#));
        assert!(restored.contains(r#""package": "/synthetic/existing""#));
        assert!(!restored.contains(MANAGED_PROVIDER_ID));
        assert!(!restored.contains("opencode-managed-switch"));
        assert_eq!(restored_value["plugins"].as_array().unwrap().len(), 1);
        assert_eq!(
            restored_value["plugins"][0]["package"],
            "/synthetic/existing"
        );
    }

    #[test]
    fn undo_refuses_when_a_managed_field_drifted() {
        let (root, store) = fixture_store();
        let (paths, binding) = fixture_binding(root.path());
        let resource = fixture_resource(root.path());
        let path = raw_file(root.path());
        fs::write(&path, b"{\"providers\":{}}\n").unwrap();
        let target = target(path.clone());
        let (prepared, _) = preview_at(&store, &target, &paths, &binding, &resource).unwrap();
        let undo_id = write_prepared(&store, &prepared).unwrap();
        let raw = fs::read_to_string(&path).unwrap();
        let drifted = raw.replace(
            "\"modelresponses\":{\"name\":\"Managed Responses\"",
            "\"modelresponses\":{\"name\":\"Drifted\"",
        );
        assert_ne!(raw, drifted);
        fs::write(&path, drifted).unwrap();
        assert!(matches!(
            undo_preview_at(&store, &target, &binding.scope_id, &undo_id),
            Err(Code::OpencodeConflict)
        ));

        fs::write(&path, &raw).unwrap();
        let drifted_plugins = document::append_array_entry(
            raw.as_bytes(),
            document::Format::Jsonc,
            "plugins",
            br#"{"package":"/synthetic/user-added"}"#,
        )
        .unwrap();
        fs::write(&path, drifted_plugins).unwrap();
        assert!(matches!(
            undo_preview_at(&store, &target, &binding.scope_id, &undo_id),
            Err(Code::OpencodeConflict)
        ));
    }

    #[test]
    fn private_binding_rejects_symlink_and_public_permissions() {
        let (root, _store) = fixture_store();
        let managed = ManagedPaths::from_root(root.path().join("opencode-managed"));
        let paths = managed.scope("0123456789abcdef0123456789abcdef").unwrap();
        fs::create_dir_all(root.path().join("redirect")).unwrap();
        std::os::unix::fs::symlink(
            root.path().join("redirect"),
            root.path().join("opencode-managed"),
        )
        .unwrap();
        assert!(read_binding(&paths).is_err());

        let (root, _store) = fixture_store();
        let managed = ManagedPaths::from_root(root.path().join("opencode-managed"));
        let binding = ManagedBinding {
            version: 1,
            scope_id: "0123456789abcdef0123456789abcdef".into(),
            instance_id: "fixture".into(),
            location: "/synthetic".into(),
            epoch: "1".into(),
        };
        let paths = managed.scope(&binding.scope_id).unwrap();
        write_binding(&paths, &binding).unwrap();
        fs::set_permissions(&paths.binding, fs::Permissions::from_mode(0o644)).unwrap();
        assert!(read_binding(&paths).is_err());
    }

    #[test]
    fn owned_scope_cleanup_removes_legacy_refusal_marker() {
        let (root, _store) = fixture_store();
        let (paths, _) = fixture_binding(root.path());
        let directory = paths.open_root().unwrap();
        write_private_at(&directory, "unsupported.json", b"{}").unwrap();
        remove_scope_files(&paths).unwrap();
        assert!(!paths.root.exists());
    }

    #[cfg(target_os = "macos")]
    #[test]
    fn unsupported_status_is_scoped_static_and_private() {
        let (root, store) = fixture_store();
        let (paths, binding) = fixture_binding(root.path());
        let set_attr = |value: &str| {
            let file = File::open(&paths.binding).unwrap();
            assert_eq!(
                unsafe {
                    libc::fsetxattr(
                        file.as_raw_fd(),
                        REFUSAL_ATTR.as_ptr(),
                        value.as_ptr().cast(),
                        value.len(),
                        0,
                        0,
                    )
                },
                0
            );
        };
        let refusal = |enabled, ready, expected| {
            unsupported_for_status(enabled, ready, expected, Some(&paths))
        };
        set_attr(UNSUPPORTED_CODE);
        let status = refusal(true, false, Some(&binding)).unwrap();
        assert_eq!(status.code, UNSUPPORTED_CODE);
        assert!(status.message.contains("暂仅允许 OpenCode 2.4.2"));
        assert!(refusal(false, false, Some(&binding)).is_none());
        assert!(refusal(true, true, Some(&binding)).is_none());
        assert!(refusal(true, false, None).is_none());
        let other = ManagedBinding {
            epoch: "2".into(),
            ..binding.clone()
        };
        assert!(refusal(true, false, Some(&other)).is_none());

        let resource = fixture_resource(root.path());
        let path = raw_file(root.path());
        let plans = Plans::default();
        plans
            .0
            .lock()
            .unwrap()
            .select(Some(path.clone()), true, false)
            .unwrap();
        let status = || status_at(&store, &plans, Some(&paths), Some(&resource)).unwrap();
        fs::write(&path, b"{}").unwrap();
        assert!(status().unsupported.is_none());
        let package = file_url(&resource.directory).unwrap();
        let mut config = serde_json::json!({
            "model": MANAGED_MODEL_REF,
            "providers": {MANAGED_PROVIDER_ID: {"models": {MANAGED_MODEL_ID: {}}}},
            "plugins": [plugin_value(&package, &other, &paths)],
        });
        fs::write(&path, config.to_string()).unwrap();
        assert!(status().configured);
        assert!(status().unsupported.is_none());
        config["plugins"][0] = plugin_value(&package, &binding, &paths);
        fs::write(&path, config.to_string()).unwrap();
        assert!(status().unsupported.is_some());
        fs::write(&path, b"{}").unwrap();
        assert!(status().unsupported.is_none());

        set_attr("untrusted plugin error");
        assert!(refusal(true, false, Some(&binding)).is_none());
        set_attr(UNSUPPORTED_CODE);
        fs::set_permissions(&paths.binding, fs::Permissions::from_mode(0o644)).unwrap();
        assert!(refusal(true, false, Some(&binding)).is_none());
        remove_scope_files(&paths).unwrap();
        assert!(refusal(true, false, Some(&binding)).is_none());
    }

    #[test]
    fn rendezvous_validation_rejects_cross_scope_expiry_and_illegal_ports() {
        let binding = ManagedBinding {
            version: 1,
            scope_id: "0123456789abcdef0123456789abcdef".into(),
            instance_id: "fixture".into(),
            location: "/synthetic".into(),
            epoch: "1".into(),
        };
        let mut rendezvous = Rendezvous {
            version: 1,
            scope_id: binding.scope_id.clone(),
            instance_id: binding.instance_id.clone(),
            location: binding.location.clone(),
            pairing_epoch: binding.epoch.clone(),
            bridge_epoch: "B".repeat(43),
            pid: 1,
            process_start_sec: 1,
            process_start_usec: 0,
            expires_at: "2099-01-01T00:00:00Z".into(),
            port: 20000,
            rpc_key: "C".repeat(43),
        };
        assert!(validate_rendezvous(&rendezvous, &binding, 0).is_ok());
        let mut cross = rendezvous.clone();
        cross.scope_id = "ffffffffffffffffffffffffffffffff".into();
        assert!(validate_rendezvous(&cross, &binding, 0).is_err());
        let mut expired = rendezvous.clone();
        expired.expires_at = "1970-01-01T00:00:00Z".into();
        assert!(validate_rendezvous(&expired, &binding, 1).is_err());
        for port in [0, 80, 1023] {
            let mut bad = rendezvous.clone();
            bad.port = port;
            assert!(validate_rendezvous(&bad, &binding, 0).is_err(), "{port}");
        }
        rendezvous.port = 65535;
        assert!(validate_rendezvous(&rendezvous, &binding, 0).is_ok());
    }

    #[cfg(target_os = "macos")]
    #[test]
    fn native_process_and_listener_fact_helper_matches_this_process() {
        let (sec, usec) = process_start_identity(std::process::id()).unwrap();
        assert!(sec > 0);
        assert!(usec < 1_000_000);
        let listener = std::net::TcpListener::bind("127.0.0.1:0").unwrap();
        let port = listener.local_addr().unwrap().port();
        assert!(listener_matches(std::process::id(), port).unwrap());
        let closed = std::net::TcpListener::bind("127.0.0.1:0").unwrap();
        let closed_port = closed.local_addr().unwrap().port();
        drop(closed);
        assert!(!listener_matches(std::process::id(), closed_port).unwrap());
    }

    use std::io::{Read, Write};
    use std::net::{TcpListener, TcpStream};
    use std::sync::mpsc::{self, Receiver};
    use std::thread;
    use std::time::Duration;

    fn read_request(stream: &mut TcpStream) -> (String, String, Vec<(String, String)>, Vec<u8>) {
        stream
            .set_read_timeout(Some(Duration::from_secs(3)))
            .unwrap();
        let mut raw = Vec::new();
        let mut buffer = [0u8; 4096];
        while !raw.windows(4).any(|window| window == b"\r\n\r\n") {
            let read = stream.read(&mut buffer).unwrap();
            assert!(read > 0);
            raw.extend_from_slice(&buffer[..read]);
        }
        let header_end = raw
            .windows(4)
            .position(|window| window == b"\r\n\r\n")
            .unwrap()
            + 4;
        let text = String::from_utf8_lossy(&raw[..header_end]).into_owned();
        let mut lines = text.split("\r\n");
        let request = lines.next().unwrap();
        let mut parts = request.split_whitespace();
        let method = parts.next().unwrap().to_owned();
        let path = parts.next().unwrap().to_owned();
        let headers: Vec<(String, String)> = lines
            .filter_map(|line| line.split_once(':'))
            .map(|(key, value)| (key.to_ascii_lowercase(), value.trim().to_owned()))
            .collect();
        let length = headers
            .iter()
            .find(|(key, _)| key == "content-length")
            .and_then(|(_, value)| value.parse::<usize>().ok())
            .unwrap_or(0);
        while raw.len() < header_end + length {
            let read = stream.read(&mut buffer).unwrap();
            assert!(read > 0);
            raw.extend_from_slice(&buffer[..read]);
        }
        (
            method,
            path,
            headers,
            raw[header_end..header_end + length].to_vec(),
        )
    }

    fn write_response(stream: &mut TcpStream, status: u16, headers: &[(&str, &str)], body: &[u8]) {
        let reason = if status == 200 { "OK" } else { "ERR" };
        let mut raw = format!("HTTP/1.1 {status} {reason}\r\n");
        for (key, value) in headers {
            raw.push_str(&format!("{key}: {value}\r\n"));
        }
        raw.push_str(&format!(
            "content-length: {}\r\nconnection: close\r\n\r\n",
            body.len()
        ));
        stream.write_all(raw.as_bytes()).unwrap();
        stream.write_all(body).unwrap();
    }

    fn control_store(root: &Path, addr: &str) -> Arc<SettingsStore> {
        let home = root.join("home");
        let config_dir = root.join("config");
        for dir in [&home, &config_dir] {
            fs::create_dir_all(dir).unwrap();
        }
        let store = SettingsStore::new(home, config_dir, Arc::new(Idle));
        let config = root.join("config.toml");
        let state = root.join("state");
        let mut settings = store.get().unwrap();
        settings.config_path = Some(config.to_str().unwrap().into());
        settings.state_dir = Some(state.to_str().unwrap().into());
        store.set(settings).unwrap();
        fs::write(
            &config,
            format!("schema_version=4\n[server]\ncontrol_addr='{addr}'"),
        )
        .unwrap();
        fs::create_dir_all(&state).unwrap();
        fs::write(state.join("control-token"), "A".repeat(43)).unwrap();
        fs::set_permissions(
            state.join("control-token"),
            fs::Permissions::from_mode(0o600),
        )
        .unwrap();
        Arc::new(store)
    }

    fn fake_core_once(
        body: String,
    ) -> (
        String,
        Receiver<(String, String, Vec<u8>)>,
        thread::JoinHandle<()>,
    ) {
        fake_core_status(200, body)
    }

    fn fake_core_status(
        status: u16,
        body: String,
    ) -> (
        String,
        Receiver<(String, String, Vec<u8>)>,
        thread::JoinHandle<()>,
    ) {
        let listener = TcpListener::bind("127.0.0.1:0").unwrap();
        let addr = listener.local_addr().unwrap().to_string();
        let (tx, rx) = mpsc::channel();
        let handle = thread::spawn(move || {
            let (mut stream, _) = listener.accept().unwrap();
            let (method, path, _headers, raw) = read_request(&mut stream);
            tx.send((method, path, raw)).unwrap();
            write_response(
                &mut stream,
                status,
                &[("content-type", "application/json")],
                body.as_bytes(),
            );
        });
        (addr, rx, handle)
    }

    #[test]
    fn control_error_preserves_the_wire_code() {
        let (addr, _rx, handle) = fake_core_status(
            409,
            r#"{"error":{"code":"selection_conflict","message":"stale"}}"#.into(),
        );
        let root = tempfile::tempdir().unwrap();
        let store = control_store(root.path(), &addr);
        assert_eq!(
            tauri::async_runtime::block_on(list_scopes_at(&store)),
            Err(CommandError::new("selection_conflict"))
        );
        handle.join().unwrap();
    }

    fn scope_json(scope_id: &str, catalog: &str) -> String {
        scope_json_with_epoch(scope_id, "7", catalog)
    }

    fn scope_json_with_epoch(scope_id: &str, epoch: &str, catalog: &str) -> String {
        scope_json_full(scope_id, "fixture", "/synthetic", epoch, catalog)
    }

    fn scope_json_full(
        scope_id: &str,
        instance_id: &str,
        location: &str,
        epoch: &str,
        catalog: &str,
    ) -> String {
        format!(
            r#"{{"scope_id":"{scope_id}","instance_id":"{instance_id}","location":"{location}","epoch":"{epoch}","selection_revision":"3","catalog":{catalog},"pending":null,"current":null,"status":"active","capabilities":{{"allocation_supported":false,"automatic_retry":false}}}}"#
        )
    }

    fn catalog_json() -> &'static str {
        r#"[{"connection_ref":"ref-a","label":"Account A","method":"chatgpt-browser","status":"available","models":[{"id":"modelresponses","label":"Managed","capabilities":["text"]}]}]"#
    }

    #[test]
    fn pair_writes_private_capability_and_returns_no_secret() {
        let scope_id = "0123456789abcdef0123456789abcdef";
        let body = format!(
            r#"{{"scope":{},"capability":"BBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBB","expires_at":"2099-01-01T00:00:00Z"}}"#,
            scope_json(scope_id, "[]")
        );
        let (addr, rx, handle) = fake_core_once(body);
        let root = tempfile::tempdir().unwrap();
        let store = control_store(root.path(), &addr);
        let receipt = tauri::async_runtime::block_on(pair_at_with_epoch(
            &store,
            PairRequest {
                instance_id: "fixture".into(),
                location: "/synthetic".into(),
                epoch: None,
            },
            "7".into(),
        ))
        .unwrap();
        handle.join().unwrap();
        let (method, path, body) = rx.recv().unwrap();
        assert_eq!(method, "POST");
        assert_eq!(path, "/api/v3/opencode-managed/scopes");
        let request: Value = serde_json::from_slice(&body).unwrap();
        assert_eq!(request["instance_id"], "fixture");
        assert_eq!(request["location"], "/synthetic");
        assert_eq!(request["epoch"], "7");
        let receipt = serde_json::to_string(&receipt).unwrap();
        assert!(!receipt.contains("BBBB"));
        assert!(!receipt.contains("capability"));
        let paths = ManagedPaths::from_store(&store).scope(scope_id).unwrap();
        let capability = fs::read(&paths.capability).unwrap();
        assert_eq!(
            fs::metadata(&paths.capability).unwrap().mode() & 0o777,
            0o600
        );
        let capability: Value = serde_json::from_slice(&capability).unwrap();
        assert_eq!(capability["capability"], "B".repeat(43));
        assert_eq!(capability["scope_id"], scope_id);
        assert_eq!(capability["instance_id"], "fixture");
        assert_eq!(capability["location"], "/synthetic");
        assert_eq!(capability["epoch"], "7");
        assert_eq!(capability["core_url"], format!("http://{addr}"));
        let binding = read_binding(&paths).unwrap();
        assert_eq!(binding.epoch, "7");
    }

    #[test]
    fn pair_rejects_a_singular_catalog_and_leaves_no_scope_files() {
        let scope_id = "0123456789abcdef0123456789abcdef";
        let body = format!(
            r#"{{"scope":{},"capability":"BBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBB","expires_at":"2099-01-01T00:00:00Z"}}"#,
            scope_json(
                scope_id,
                r#"{"connection_ref":"ref-a","label":"Account A","method":"unknown","status":"unknown","models":[]}"#
            )
        );
        let (addr, _rx, handle) = fake_core_once(body);
        let root = tempfile::tempdir().unwrap();
        let store = control_store(root.path(), &addr);
        assert_eq!(
            tauri::async_runtime::block_on(pair_at_with_epoch(
                &store,
                PairRequest {
                    instance_id: "fixture".into(),
                    location: "/synthetic".into(),
                    epoch: None,
                },
                "7".into(),
            )),
            Err(CommandError::from(Code::Protocol))
        );
        handle.join().unwrap();
        assert!(!ManagedPaths::from_store(&store)
            .scope(scope_id)
            .unwrap()
            .root
            .exists());
    }

    struct FakeScope {
        scope_id: String,
        instance_id: String,
        location: String,
        epoch: String,
    }

    #[derive(Default)]
    struct FakeCoreState {
        scopes: Vec<FakeScope>,
        requests: Vec<(String, String)>,
        pair_epochs: Vec<String>,
        next_scope: u32,
        /// Reject this many pair requests; the first installs `conflict_bump`.
        conflicts: usize,
        conflict_bump: Option<String>,
    }

    struct FakeCore {
        addr: String,
        state: Arc<Mutex<FakeCoreState>>,
        handle: thread::JoinHandle<()>,
    }

    impl FakeCore {
        fn finish(self) -> FakeCoreState {
            self.handle.join().unwrap();
            Arc::try_unwrap(self.state)
                .ok()
                .unwrap()
                .into_inner()
                .unwrap()
        }
    }

    /// Narrow loopback Core that models the real authority's strict epoch rule:
    /// a pair replaces the same instance/location only for a strictly larger
    /// canonical decimal epoch; otherwise it returns `scope_conflict`.
    fn fake_managed_core(expected: usize, state: FakeCoreState) -> FakeCore {
        let listener = TcpListener::bind("127.0.0.1:0").unwrap();
        listener.set_nonblocking(true).unwrap();
        let addr = listener.local_addr().unwrap().to_string();
        let state = Arc::new(Mutex::new(state));
        let shared = Arc::clone(&state);
        let handle = thread::spawn(move || {
            for _ in 0..expected {
                let mut stream = accept_fake(&listener);
                let (method, path, _headers, raw) = read_request(&mut stream);
                let (status, body) = {
                    let mut state = shared.lock().unwrap();
                    state.requests.push((method.clone(), path.clone()));
                    fake_managed_response(&mut state, &method, &path, &raw)
                };
                write_response(
                    &mut stream,
                    status,
                    &[("content-type", "application/json")],
                    body.as_bytes(),
                );
            }
        });
        FakeCore {
            addr,
            state,
            handle,
        }
    }

    fn accept_fake(listener: &TcpListener) -> TcpStream {
        let deadline = std::time::Instant::now() + Duration::from_secs(10);
        loop {
            match listener.accept() {
                Ok((stream, _)) => {
                    stream.set_nonblocking(false).unwrap();
                    return stream;
                }
                Err(error) if error.kind() == std::io::ErrorKind::WouldBlock => {
                    assert!(std::time::Instant::now() < deadline, "fake core timed out");
                    thread::sleep(Duration::from_millis(5));
                }
                Err(error) => panic!("fake core accept: {error}"),
            }
        }
    }

    fn fake_managed_response(
        state: &mut FakeCoreState,
        method: &str,
        path: &str,
        raw: &[u8],
    ) -> (u16, String) {
        if method == "GET" && path == "/api/v3/opencode-managed/scopes" {
            let scopes: Vec<String> = state
                .scopes
                .iter()
                .map(|scope| {
                    scope_json_full(
                        &scope.scope_id,
                        &scope.instance_id,
                        &scope.location,
                        &scope.epoch,
                        "[]",
                    )
                })
                .collect();
            return (200, format!(r#"{{"scopes":[{}]}}"#, scopes.join(",")));
        }
        if method != "POST" || path != "/api/v3/opencode-managed/scopes" {
            return (
                404,
                r#"{"error":{"code":"not_found","message":"unexpected"}}"#.into(),
            );
        }
        let request: Value = serde_json::from_slice(raw).unwrap();
        let instance_id = request["instance_id"].as_str().unwrap().to_owned();
        let location = request["location"].as_str().unwrap().to_owned();
        let epoch = request["epoch"].as_str().unwrap().to_owned();
        state.pair_epochs.push(epoch.clone());
        let current = state
            .scopes
            .iter()
            .filter(|scope| scope.instance_id == instance_id && scope.location == location)
            .map(|scope| scope.epoch.clone())
            .max_by(|left, right| compare_decimal(left, right));
        let mut conflict = current
            .as_deref()
            .is_some_and(|current| compare_decimal(&epoch, current).is_le());
        if state.conflicts > 0 {
            state.conflicts -= 1;
            // A 409 proves the Core already holds an epoch at least as high as
            // the candidate. Model the concurrent winner advancing it.
            let bump = state.conflict_bump.take().or_else(|| {
                current
                    .as_deref()
                    .and_then(|value| increment_decimal(value).ok())
            });
            if let Some(bump) = bump {
                replace_fake_scope(state, &instance_id, &location, &bump);
            }
            conflict = true;
        }
        if conflict {
            return (
                409,
                r#"{"error":{"code":"scope_conflict","message":"stale epoch"}}"#.into(),
            );
        }
        replace_fake_scope(state, &instance_id, &location, &epoch);
        let scope = state.scopes.last().unwrap();
        let body = format!(
            r#"{{"scope":{},"capability":"{}","expires_at":"2099-01-01T00:00:00Z"}}"#,
            scope_json_full(
                &scope.scope_id,
                &scope.instance_id,
                &scope.location,
                &scope.epoch,
                "[]"
            ),
            "B".repeat(43)
        );
        (200, body)
    }

    fn replace_fake_scope(
        state: &mut FakeCoreState,
        instance_id: &str,
        location: &str,
        epoch: &str,
    ) {
        state
            .scopes
            .retain(|scope| scope.instance_id != instance_id || scope.location != location);
        state.next_scope += 1;
        state.scopes.push(FakeScope {
            scope_id: format!("{:032x}", state.next_scope),
            instance_id: instance_id.into(),
            location: location.into(),
            epoch: epoch.into(),
        });
    }

    fn approved_binding(
        store: &SettingsStore,
        scope_id: &str,
        instance_id: &str,
        location: &str,
        epoch: &str,
    ) {
        let binding = ManagedBinding {
            version: 1,
            scope_id: scope_id.into(),
            instance_id: instance_id.into(),
            location: location.into(),
            epoch: epoch.into(),
        };
        let paths = ManagedPaths::from_store(store).scope(scope_id).unwrap();
        write_binding(&paths, &binding).unwrap();
    }

    fn pairing_request() -> PairRequest {
        PairRequest {
            instance_id: "fixture".into(),
            location: "/synthetic".into(),
            epoch: None,
        }
    }

    #[test]
    fn native_owns_the_initial_pairing_epoch() {
        let core = fake_managed_core(2, FakeCoreState::default());
        let root = tempfile::tempdir().unwrap();
        let store = control_store(root.path(), &core.addr);
        let receipt = tauri::async_runtime::block_on(pair_at(
            &store,
            PairRequest {
                instance_id: "fixture".into(),
                location: "/synthetic".into(),
                epoch: Some("999".into()),
            },
        ))
        .unwrap();
        let state = core.finish();
        assert_eq!(state.requests.len(), 2);
        assert_eq!(state.requests[0].0, "GET");
        assert_eq!(state.requests[1].0, "POST");
        let sent_epoch = &state.pair_epochs[0];
        assert_ne!(sent_epoch, "999");
        assert!(decimal(sent_epoch));
        assert_eq!(&receipt.scope.epoch, sent_epoch);
        let paths = ManagedPaths::from_store(&store)
            .scope(&receipt.scope.scope_id)
            .unwrap();
        let binding = read_binding(&paths).unwrap();
        assert_eq!(&binding.epoch, sent_epoch);
    }

    #[test]
    fn pairing_epoch_advances_past_private_and_live_core_epochs() {
        let initial = FakeCoreState {
            scopes: vec![
                FakeScope {
                    scope_id: "1".repeat(32),
                    instance_id: "fixture".into(),
                    location: "/synthetic".into(),
                    epoch: "9223372036854775808".into(),
                },
                FakeScope {
                    scope_id: "2".repeat(32),
                    instance_id: "fixture".into(),
                    location: "/elsewhere".into(),
                    epoch: "9999999999999999999".into(),
                },
                FakeScope {
                    scope_id: "3".repeat(32),
                    instance_id: "other".into(),
                    location: "/synthetic".into(),
                    epoch: "9999999999999999999".into(),
                },
            ],
            next_scope: 3,
            ..Default::default()
        };
        let core = fake_managed_core(2, initial);
        let root = tempfile::tempdir().unwrap();
        let store = control_store(root.path(), &core.addr);
        approved_binding(
            &store,
            &"f".repeat(32),
            "fixture",
            "/synthetic",
            "9223372036854775807",
        );
        let receipt = tauri::async_runtime::block_on(pair_at(&store, pairing_request())).unwrap();
        let state = core.finish();
        assert_eq!(state.pair_epochs, vec!["9223372036854775809"]);
        assert_eq!(receipt.scope.epoch, "9223372036854775809");
        let managed = ManagedPaths::from_store(&store);
        let binding = read_binding(&managed.scope(&receipt.scope.scope_id).unwrap()).unwrap();
        assert_eq!(binding.epoch, "9223372036854775809");
        let previous = read_binding(&managed.scope(&"f".repeat(32)).unwrap()).unwrap();
        assert_eq!(previous.epoch, "9223372036854775807");
    }

    #[test]
    fn pairing_epoch_advances_past_a_private_binding_after_core_restart() {
        let core = fake_managed_core(2, FakeCoreState::default());
        let root = tempfile::tempdir().unwrap();
        let store = control_store(root.path(), &core.addr);
        approved_binding(&store, &"f".repeat(32), "fixture", "/synthetic", "100");
        let receipt = tauri::async_runtime::block_on(pair_at(&store, pairing_request())).unwrap();
        let state = core.finish();
        assert_eq!(state.pair_epochs, vec!["101"]);
        assert_eq!(receipt.scope.epoch, "101");
    }

    #[test]
    fn pairing_epoch_advances_past_a_live_core_scope_without_a_binding() {
        let initial = FakeCoreState {
            scopes: vec![FakeScope {
                scope_id: "1".repeat(32),
                instance_id: "fixture".into(),
                location: "/synthetic".into(),
                epoch: "50".into(),
            }],
            next_scope: 1,
            ..Default::default()
        };
        let core = fake_managed_core(2, initial);
        let root = tempfile::tempdir().unwrap();
        let store = control_store(root.path(), &core.addr);
        let receipt = tauri::async_runtime::block_on(pair_at(&store, pairing_request())).unwrap();
        let state = core.finish();
        assert_eq!(state.pair_epochs, vec!["51"]);
        assert_eq!(receipt.scope.epoch, "51");
    }

    #[test]
    fn repeated_pairing_advances_strictly_and_replaces_the_previous_scope() {
        let core = fake_managed_core(4, FakeCoreState::default());
        let root = tempfile::tempdir().unwrap();
        let store = control_store(root.path(), &core.addr);
        approved_binding(&store, &"f".repeat(32), "fixture", "/synthetic", "41");
        let first = tauri::async_runtime::block_on(pair_at(&store, pairing_request())).unwrap();
        let second = tauri::async_runtime::block_on(pair_at(&store, pairing_request())).unwrap();
        let state = core.finish();
        assert_eq!(state.pair_epochs, vec!["42", "43"]);
        assert_eq!(first.scope.epoch, "42");
        assert_eq!(second.scope.epoch, "43");
        assert_ne!(first.scope.scope_id, second.scope.scope_id);
        // The narrow Core keeps only the newest scope for this identity.
        assert_eq!(state.scopes.len(), 1);
        assert_eq!(state.scopes[0].epoch, "43");
        let managed = ManagedPaths::from_store(&store);
        let first_binding = read_binding(&managed.scope(&first.scope.scope_id).unwrap()).unwrap();
        let second_binding = read_binding(&managed.scope(&second.scope.scope_id).unwrap()).unwrap();
        assert_eq!(first_binding.epoch, "42");
        assert_eq!(second_binding.epoch, "43");
    }

    #[test]
    fn pairing_epoch_conflict_rereads_the_live_max_and_succeeds() {
        let initial = FakeCoreState {
            scopes: vec![FakeScope {
                scope_id: "1".repeat(32),
                instance_id: "fixture".into(),
                location: "/synthetic".into(),
                epoch: "10".into(),
            }],
            next_scope: 1,
            conflicts: 1,
            conflict_bump: Some("15".into()),
            ..Default::default()
        };
        let core = fake_managed_core(4, initial);
        let root = tempfile::tempdir().unwrap();
        let store = control_store(root.path(), &core.addr);
        let receipt = tauri::async_runtime::block_on(pair_at(&store, pairing_request())).unwrap();
        let state = core.finish();
        assert_eq!(state.requests.len(), 4);
        assert_eq!(state.pair_epochs, vec!["11", "16"]);
        assert_eq!(receipt.scope.epoch, "16");
        let binding = read_binding(
            &ManagedPaths::from_store(&store)
                .scope(&receipt.scope.scope_id)
                .unwrap(),
        )
        .unwrap();
        assert_eq!(binding.epoch, "16");
    }

    #[test]
    fn pairing_epoch_conflict_is_bounded_and_writes_no_fake_pairing() {
        let initial = FakeCoreState {
            scopes: vec![FakeScope {
                scope_id: "1".repeat(32),
                instance_id: "fixture".into(),
                location: "/synthetic".into(),
                epoch: "10".into(),
            }],
            conflicts: 99,
            ..Default::default()
        };
        let core = fake_managed_core(6, initial);
        let root = tempfile::tempdir().unwrap();
        let store = control_store(root.path(), &core.addr);
        assert_eq!(
            tauri::async_runtime::block_on(pair_at(&store, pairing_request())),
            Err(CommandError::new("scope_conflict"))
        );
        let state = core.finish();
        assert_eq!(state.pair_epochs, vec!["11", "12", "13"]);
        assert!(!ManagedPaths::from_store(&store)
            .root
            .join("scopes")
            .exists());
    }

    #[test]
    fn pairing_epoch_exhaustion_is_an_explicit_conflict_before_pairing() {
        let core = fake_managed_core(1, FakeCoreState::default());
        let root = tempfile::tempdir().unwrap();
        let store = control_store(root.path(), &core.addr);
        approved_binding(
            &store,
            &"f".repeat(32),
            "fixture",
            "/synthetic",
            "9999999999999999999",
        );
        assert_eq!(
            tauri::async_runtime::block_on(pair_at(&store, pairing_request())),
            Err(CommandError::new("opencode_conflict"))
        );
        let state = core.finish();
        assert_eq!(state.requests.len(), 1);
        assert!(state.pair_epochs.is_empty());
        let scopes = ManagedPaths::from_store(&store).root.join("scopes");
        assert_eq!(fs::read_dir(scopes).unwrap().count(), 1);
    }

    #[test]
    fn pairing_epoch_refuses_an_unreadable_private_binding_instead_of_guessing() {
        let core = fake_managed_core(0, FakeCoreState::default());
        let root = tempfile::tempdir().unwrap();
        let store = control_store(root.path(), &core.addr);
        approved_binding(&store, &"f".repeat(32), "fixture", "/synthetic", "100");
        let binding = ManagedPaths::from_store(&store)
            .scope(&"f".repeat(32))
            .unwrap()
            .binding;
        fs::set_permissions(&binding, fs::Permissions::from_mode(0o644)).unwrap();
        assert_eq!(
            tauri::async_runtime::block_on(pair_at(&store, pairing_request())),
            Err(CommandError::new("settings_invalid"))
        );
        let state = core.finish();
        assert!(state.pair_epochs.is_empty());
    }

    #[test]
    fn pair_rejects_a_core_epoch_mismatch_without_writing_scope_files() {
        let scope_id = "0123456789abcdef0123456789abcdef";
        let body = format!(
            r#"{{"scope":{},"capability":"BBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBB","expires_at":"2099-01-01T00:00:00Z"}}"#,
            scope_json_with_epoch(scope_id, "8", "[]")
        );
        let (addr, _rx, handle) = fake_core_once(body);
        let root = tempfile::tempdir().unwrap();
        let store = control_store(root.path(), &addr);
        assert_eq!(
            tauri::async_runtime::block_on(pair_at_with_epoch(
                &store,
                PairRequest {
                    instance_id: "fixture".into(),
                    location: "/synthetic".into(),
                    epoch: None,
                },
                "7".into(),
            )),
            Err(CommandError::from(Code::Protocol))
        );
        handle.join().unwrap();
        assert!(!ManagedPaths::from_store(&store)
            .scope(scope_id)
            .unwrap()
            .root
            .exists());
    }

    #[test]
    fn pairing_epoch_math_is_decimal_and_never_truncates() {
        use std::cmp::Ordering;
        assert_eq!(compare_decimal("9", "10"), Ordering::Less);
        assert_eq!(compare_decimal("10", "9"), Ordering::Greater);
        assert_eq!(
            compare_decimal("9223372036854775808", "9223372036854775807"),
            Ordering::Greater
        );
        assert_eq!(increment_decimal("9").unwrap(), "10");
        assert_eq!(
            increment_decimal("9223372036854775807").unwrap(),
            "9223372036854775808"
        );
        assert_eq!(
            increment_decimal("9999999999999999998").unwrap(),
            "9999999999999999999"
        );
        assert_eq!(
            increment_decimal("9999999999999999999"),
            Err(Code::OpencodeConflict)
        );
    }

    #[test]
    fn selection_uses_the_final_64hex_config_revision_and_catalog_array() {
        let scope_id = "0123456789abcdef0123456789abcdef";
        let revision = "a".repeat(64);
        let body = scope_json(scope_id, catalog_json());
        let (addr, rx, handle) = fake_core_once(body);
        let root = tempfile::tempdir().unwrap();
        let store = control_store(root.path(), &addr);
        let result = tauri::async_runtime::block_on(select_scope_at(
            &store,
            scope_id,
            SelectionRequest {
                selection_revision: "3".into(),
                target: ManagedTarget::Api {
                    endpoint: "chat".into(),
                    provider: "local-router".into(),
                    model: "build".into(),
                    config_revision: revision.clone(),
                },
            },
        ))
        .unwrap();
        handle.join().unwrap();
        let (method, path, raw) = rx.recv().unwrap();
        assert_eq!(method, "POST");
        assert_eq!(
            path,
            format!("/api/v3/opencode-managed/scopes/{scope_id}/selection")
        );
        let sent: Value = serde_json::from_slice(&raw).unwrap();
        assert_eq!(sent["selection_revision"], "3");
        assert_eq!(sent["target"]["config_revision"], revision);
        assert_eq!(result.catalog.len(), 1);
        assert_eq!(result.catalog[0].models[0].id, "modelresponses");
    }

    #[test]
    fn selection_rejects_a_decimal_config_revision_before_network() {
        let listener = TcpListener::bind("127.0.0.1:0").unwrap();
        listener.set_nonblocking(true).unwrap();
        let root = tempfile::tempdir().unwrap();
        let store = control_store(root.path(), &listener.local_addr().unwrap().to_string());
        assert_eq!(
            tauri::async_runtime::block_on(select_scope_at(
                &store,
                "0123456789abcdef0123456789abcdef",
                SelectionRequest {
                    selection_revision: "3".into(),
                    target: ManagedTarget::Api {
                        endpoint: "chat".into(),
                        provider: "local-router".into(),
                        model: "build".into(),
                        config_revision: "12".into(),
                    },
                },
            )),
            Err(CommandError::from(Code::InvalidRequest))
        );
        assert!(listener.accept().is_err());
    }

    #[test]
    fn scope_list_parses_a_catalog_array_and_rejects_unknown_fields() {
        let scope_id = "0123456789abcdef0123456789abcdef";
        let body = format!(r#"{{"scopes":[{}]}}"#, scope_json(scope_id, catalog_json()));
        let (addr, _rx, handle) = fake_core_once(body);
        let root = tempfile::tempdir().unwrap();
        let store = control_store(root.path(), &addr);
        let list = tauri::async_runtime::block_on(list_scopes_at(&store)).unwrap();
        handle.join().unwrap();
        assert_eq!(list.scopes.len(), 1);
        assert_eq!(list.scopes[0].catalog[0].connection_ref, "ref-a");

        let (addr, _rx, handle) = fake_core_once(
            r#"{"scopes":[{"scope_id":"0123456789abcdef0123456789abcdef","unexpected":true}]}"#
                .into(),
        );
        let root = tempfile::tempdir().unwrap();
        let store = control_store(root.path(), &addr);
        assert_eq!(
            tauri::async_runtime::block_on(list_scopes_at(&store)),
            Err(CommandError::from(Code::Protocol))
        );
        handle.join().unwrap();
    }

    #[derive(Clone, Copy)]
    enum Tamper {
        None,
        Status,
        Body,
        Nonce,
        Mac,
    }

    struct BridgeFixture {
        paths: ScopePaths,
        binding: ManagedBinding,
        rendezvous: Rendezvous,
        listener: TcpListener,
    }

    fn bridge_fixture(root: &Path) -> BridgeFixture {
        let listener = TcpListener::bind("127.0.0.1:0").unwrap();
        let port = listener.local_addr().unwrap().port();
        let managed = ManagedPaths::from_root(root.join("opencode-managed"));
        let binding = ManagedBinding {
            version: 1,
            scope_id: "0123456789abcdef0123456789abcdef".into(),
            instance_id: "fixture".into(),
            location: "/synthetic".into(),
            epoch: "7".into(),
        };
        let paths = managed.scope(&binding.scope_id).unwrap();
        write_binding(&paths, &binding).unwrap();
        let (sec, usec) = process_start_identity(std::process::id()).unwrap();
        let rendezvous = Rendezvous {
            version: 1,
            scope_id: binding.scope_id.clone(),
            instance_id: binding.instance_id.clone(),
            location: binding.location.clone(),
            pairing_epoch: binding.epoch.clone(),
            bridge_epoch: URL_SAFE_NO_PAD.encode([9u8; 32]),
            pid: std::process::id(),
            process_start_sec: sec,
            process_start_usec: usec,
            expires_at: "2099-01-01T00:00:00Z".into(),
            port,
            rpc_key: URL_SAFE_NO_PAD.encode([7u8; 32]),
        };
        let directory = paths.open_root().unwrap();
        write_private_at(
            &directory,
            "rendezvous.json",
            &serde_json::to_vec(&rendezvous).unwrap(),
        )
        .unwrap();
        BridgeFixture {
            paths,
            binding,
            rendezvous,
            listener,
        }
    }

    fn fake_bridge(
        listener: TcpListener,
        rendezvous: Rendezvous,
        responses: Vec<(u16, Vec<u8>, Tamper)>,
    ) -> (Receiver<(String, String, Vec<u8>)>, thread::JoinHandle<()>) {
        let (tx, rx) = mpsc::channel();
        let handle = thread::spawn(move || {
            for (status, body, tamper) in responses {
                let (mut stream, _) = listener.accept().unwrap();
                let (method, path, headers, raw) = read_request(&mut stream);
                let header = |name: &str| {
                    headers
                        .iter()
                        .find(|(key, _)| key == name)
                        .map(|(_, value)| value.clone())
                        .unwrap()
                };
                let nonce = header(RPC_NONCE_HEADER);
                let action: Value = serde_json::from_slice(&raw).unwrap();
                let action = action["action"].as_str().unwrap().to_owned();
                let body_hash = hex(&crate::manager::hash::sha256_bytes(&raw));
                let key = URL_SAFE_NO_PAD.decode(&rendezvous.rpc_key).unwrap();
                let request_mac = URL_SAFE_NO_PAD.encode(hmac_sha256(
                    &key,
                    &request_canonical(&rendezvous, &nonce, &action, &body_hash),
                ));
                assert_eq!(header(RPC_MAC_HEADER), request_mac);
                let (response_nonce, mac_body, send_body, mac_status, send_status) = match tamper {
                    Tamper::None => (nonce.clone(), body.clone(), body.clone(), status, status),
                    Tamper::Status => (nonce.clone(), body.clone(), body.clone(), status, 500),
                    Tamper::Body => {
                        let mut changed = body.clone();
                        changed.push(b' ');
                        (nonce.clone(), body.clone(), changed, status, status)
                    }
                    Tamper::Nonce => ("A".repeat(22), body.clone(), body.clone(), status, status),
                    Tamper::Mac => (nonce.clone(), body.clone(), body.clone(), status, status),
                };
                let response_hash = hex(&crate::manager::hash::sha256_bytes(&mac_body));
                let mut mac = URL_SAFE_NO_PAD.encode(hmac_sha256(
                    &key,
                    &response_canonical(
                        &rendezvous,
                        &response_nonce,
                        &action,
                        &response_hash,
                        mac_status,
                    ),
                ));
                if matches!(tamper, Tamper::Mac) {
                    mac = "A".repeat(43);
                }
                tx.send((method, path, raw)).unwrap();
                write_response(
                    &mut stream,
                    send_status,
                    &[
                        ("content-type", "application/json"),
                        (RPC_MAC_HEADER, mac.as_str()),
                    ],
                    &send_body,
                );
            }
        });
        (rx, handle)
    }

    fn catalog_response(action: &str, catalog: &str) -> Vec<u8> {
        format!(r#"{{"version":1,"action":"{action}","catalog":{catalog}}}"#).into_bytes()
    }

    #[test]
    fn rpc_list_and_identify_use_final_catalog_and_verified_mac() {
        let root = tempfile::tempdir().unwrap();
        let fixture = bridge_fixture(root.path());
        let catalog = r#"[{"connection_ref":"ref-a","label":"Account A","method":"chatgpt-browser","status":"available","models":[{"id":"modelresponses","label":"Managed","capabilities":["text"]}]}]"#;
        let (rx, handle) = fake_bridge(
            fixture.listener,
            fixture.rendezvous.clone(),
            vec![
                (200, catalog_response("listAccounts", catalog), Tamper::None),
                (
                    200,
                    catalog_response("identifyAccounts", catalog),
                    Tamper::None,
                ),
            ],
        );
        let state = AccountsState::default();
        let listed = tauri::async_runtime::block_on(list_accounts_at(
            &fixture.paths,
            &fixture.binding,
            &state,
        ))
        .unwrap();
        assert_eq!(listed.catalog[0].connection_ref, "ref-a");
        assert_eq!(listed.catalog[0].models[0].id, "modelresponses");
        assert_eq!(listed.catalog[0].models[0].capabilities, vec!["text"]);
        let identified = tauri::async_runtime::block_on(identify_accounts_at(
            &fixture.paths,
            &fixture.binding,
            &state,
            &IdentifyRequest {
                scope_id: fixture.binding.scope_id.clone(),
                connection_refs: vec!["ref-a".into()],
                confirmed: true,
            },
        ))
        .unwrap();
        assert_eq!(identified.catalog.len(), 1);
        handle.join().unwrap();
        let (method, path, raw) = rx.recv().unwrap();
        assert_eq!(method, "POST");
        assert_eq!(path, RPC_PATH);
        let sent: Value = serde_json::from_slice(&raw).unwrap();
        assert_eq!(sent["action"], "listAccounts");
        let (_, _, raw) = rx.recv().unwrap();
        let sent: Value = serde_json::from_slice(&raw).unwrap();
        assert_eq!(sent["action"], "identifyAccounts");
        assert_eq!(
            sent["payload"]["connection_refs"],
            serde_json::json!(["ref-a"])
        );
    }

    #[test]
    fn rpc_rejects_tampered_response_status_body_nonce_and_mac() {
        for tamper in [Tamper::Status, Tamper::Body, Tamper::Nonce, Tamper::Mac] {
            let root = tempfile::tempdir().unwrap();
            let fixture = bridge_fixture(root.path());
            let (rx, handle) = fake_bridge(
                fixture.listener,
                fixture.rendezvous.clone(),
                vec![(200, catalog_response("listAccounts", "[]"), tamper)],
            );
            let state = AccountsState::default();
            assert_eq!(
                tauri::async_runtime::block_on(list_accounts_at(
                    &fixture.paths,
                    &fixture.binding,
                    &state,
                )),
                Err(Code::Protocol)
            );
            handle.join().unwrap();
            rx.recv().unwrap();
        }
    }

    #[test]
    fn identify_requires_confirmation_and_selected_refs_without_network() {
        let root = tempfile::tempdir().unwrap();
        let fixture = bridge_fixture(root.path());
        fixture.listener.set_nonblocking(true).unwrap();
        let state = AccountsState::default();
        state.0.lock().unwrap().listed.insert(
            fixture.binding.scope_id.clone(),
            BTreeSet::from(["ref-a".into()]),
        );
        for request in [
            IdentifyRequest {
                scope_id: fixture.binding.scope_id.clone(),
                connection_refs: vec![],
                confirmed: true,
            },
            IdentifyRequest {
                scope_id: fixture.binding.scope_id.clone(),
                connection_refs: vec!["ref-a".into()],
                confirmed: false,
            },
            IdentifyRequest {
                scope_id: fixture.binding.scope_id.clone(),
                connection_refs: vec!["ref-b".into()],
                confirmed: true,
            },
        ] {
            assert_eq!(
                tauri::async_runtime::block_on(identify_accounts_at(
                    &fixture.paths,
                    &fixture.binding,
                    &state,
                    &request,
                )),
                Err(Code::InvalidRequest)
            );
        }
        assert!(fixture.listener.accept().is_err());
    }

    fn redirect_on(listener: TcpListener, location: String) -> thread::JoinHandle<()> {
        thread::spawn(move || {
            let (mut stream, _) = listener.accept().unwrap();
            let _ = read_request(&mut stream);
            write_response(
                &mut stream,
                302,
                &[("location", location.as_str())],
                b"redirect",
            );
        })
    }

    #[test]
    fn rpc_and_control_never_follow_redirects() {
        let target = TcpListener::bind("127.0.0.1:0").unwrap();
        target.set_nonblocking(true).unwrap();
        let target_addr = target.local_addr().unwrap().to_string();
        let root = tempfile::tempdir().unwrap();
        let fixture = bridge_fixture(root.path());
        let handle = redirect_on(fixture.listener, format!("http://{target_addr}/steal"));
        let state = AccountsState::default();
        assert!(tauri::async_runtime::block_on(list_accounts_at(
            &fixture.paths,
            &fixture.binding,
            &state,
        ))
        .is_err());
        handle.join().unwrap();
        assert!(target.accept().is_err());

        let target = TcpListener::bind("127.0.0.1:0").unwrap();
        target.set_nonblocking(true).unwrap();
        let target_addr = target.local_addr().unwrap().to_string();
        let listener = TcpListener::bind("127.0.0.1:0").unwrap();
        let addr = listener.local_addr().unwrap().to_string();
        let handle = redirect_on(listener, format!("http://{target_addr}/steal"));
        let root = tempfile::tempdir().unwrap();
        let store = control_store(root.path(), &addr);
        assert_eq!(
            tauri::async_runtime::block_on(list_scopes_at(&store)),
            Err(CommandError::from(Code::ConnectFailed))
        );
        handle.join().unwrap();
        assert!(target.accept().is_err());
    }

    #[test]
    fn rendezvous_file_requires_private_regular_file_and_matching_process() {
        let root = tempfile::tempdir().unwrap();
        let fixture = bridge_fixture(root.path());
        assert!(read_rendezvous(&fixture.paths, &fixture.binding, 0).is_ok());
        fs::set_permissions(&fixture.paths.rendezvous, fs::Permissions::from_mode(0o644)).unwrap();
        assert!(read_rendezvous(&fixture.paths, &fixture.binding, 0).is_err());

        let root = tempfile::tempdir().unwrap();
        let fixture = bridge_fixture(root.path());
        let mut wrong = fixture.rendezvous.clone();
        wrong.process_start_usec = wrong.process_start_usec.wrapping_add(1);
        let directory = fixture.paths.open_root().unwrap();
        write_private_at(
            &directory,
            "rendezvous.json",
            &serde_json::to_vec(&wrong).unwrap(),
        )
        .unwrap();
        assert!(read_rendezvous(&fixture.paths, &fixture.binding, 0).is_err());
    }
}
