use crate::error::Code;
use crate::opencode_picker::{choose_config_file, PickerMode};
use crate::{
    core::CoreManager,
    manager::ManagerError,
    services,
    settings::{Settings, SettingsStore},
};
use serde::{Deserialize, Serialize};
use serde_json::Value;
use std::{
    collections::BTreeSet,
    ffi::{CString, OsStr, OsString},
    fs::{self, File},
    io::Read,
    os::fd::{AsRawFd, FromRawFd},
    os::unix::fs::{MetadataExt, PermissionsExt},
    path::{Path, PathBuf},
    sync::{Arc, Mutex},
    time::{SystemTime, UNIX_EPOCH},
};
use tauri::Manager;

mod document;
pub(crate) mod editor;
pub(crate) mod managed;
pub(crate) mod quota;
mod undo;

#[derive(Clone, Copy, Debug, Default, Deserialize, PartialEq, Eq)]
pub enum Version {
    #[default]
    #[serde(rename = "1")]
    V1,
    #[serde(rename = "2")]
    V2,
}
impl Version {
    fn providers(self) -> &'static str {
        match self {
            Self::V1 => "provider",
            Self::V2 => "providers",
        }
    }
    fn options(self) -> &'static str {
        match self {
            Self::V1 => "options",
            Self::V2 => "settings",
        }
    }
}
// The live provider id is Sluice. The two pre-rename ids are persisted input
// from older releases: they stay readable but this software never writes them
// again and does not rename them automatically.
pub(super) const ROUTER_PROVIDER: &str = "sluice";
pub(super) const LEGACY_ROUTER_PROVIDERS: [&str; 2] = ["model-router", "local-router"];
pub(super) const ROUTER_PROVIDERS: [&str; 3] = [
    ROUTER_PROVIDER,
    LEGACY_ROUTER_PROVIDERS[0],
    LEGACY_ROUTER_PROVIDERS[1],
];

#[derive(Debug, Serialize)]
pub struct Check {
    state: &'static str,
    reason: String,
    details: Vec<String>,
    shadow: bool,
    evidence: Option<CheckEvidence>,
    target: Target,
}
#[derive(Debug, Serialize)]
pub struct CheckEvidence {
    version: &'static str,
    checked_at: u64,
    provider_fingerprint: String,
    core_target_fingerprint: String,
    configuration_matches: bool,
}
// Canonical checks read one entry shape: v2 candidates have top-level headers,
// while the untouched v1 tree keeps them under options.
fn router_headers(local: &Value, version: Version) -> &Value {
    let headers = &local["headers"];
    if version == Version::V1 && headers.is_null() {
        &local["options"]["headers"]
    } else {
        headers
    }
}
// Only this projection is hashed. Paths, key values, env values and arbitrary
// header/model fields never participate, even when the file is invalid.
fn fingerprint_projection(local: &Value, version: Version) -> Value {
    let base = local["options"]["baseURL"]
        .as_str()
        .and_then(|raw| reqwest::Url::parse(raw).ok())
        .filter(|u| {
            u.scheme() == "http"
                && u.host_str() == Some("127.0.0.1")
                && u.port().is_some()
                && u.path() == "/v1"
                && u.username().is_empty()
                && u.password().is_none()
                && u.query().is_none()
                && u.fragment().is_none()
        })
        .map(|u| u.to_string())
        .unwrap_or_else(|| "invalid".into());
    let reference = local["options"]["apiKey"]
        .as_str()
        .map(|k| {
            if k.starts_with("{file:") && k.ends_with('}') {
                "file"
            } else if k.starts_with("{env:") && k.ends_with('}') {
                "env"
            } else {
                "literal"
            }
        })
        .unwrap_or("missing");
    let models: Vec<_> = local["models"]
        .as_object()
        .map(|m| {
            m.keys()
                .map(|id| {
                    if crate::control::slug(id) {
                        id.as_str()
                    } else {
                        "invalid"
                    }
                })
                .collect()
        })
        .unwrap_or_default();
    let headers = router_headers(local, version);
    let marker: Vec<_> = headers
        .as_object()
        .map(|m| {
            m.iter()
                .filter(|(k, _)| k.eq_ignore_ascii_case("X-ModelRouter-Client"))
                .map(|(_, v)| {
                    if v.as_str() == Some("opencode") {
                        "opencode"
                    } else {
                        "invalid"
                    }
                })
                .collect()
        })
        .unwrap_or_default();
    serde_json::json!({"base_url":base,"routes":models,"reference_type":reference,"client_marker":marker})
}
fn observation_fingerprint(value: &Value) -> String {
    use std::hash::{Hash, Hasher};
    let mut h = std::collections::hash_map::DefaultHasher::new();
    value.to_string().hash(&mut h);
    format!("{:016x}", h.finish())
}
#[derive(Clone, Debug, Serialize)]
pub struct Target {
    pub(super) path: PathBuf,
    pub(super) is_default: bool,
    pub(super) chosen: bool,
    pub(super) missing: bool,
    pub(super) generation: String,
}
#[derive(Clone, Copy, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum TargetAction {
    Open,
    Choose,
    Default,
    Remembered,
}
pub(super) const LIMIT: usize = 1024 * 1024;
fn strict(raw: &[u8]) -> Result<(Value, document::Node), Code> {
    let document = document::parse(raw, document::Format::Json)?;
    Ok((document.value, document.root))
}
fn jsonc(raw: &[u8]) -> Result<Value, Code> {
    Ok(document::parse(raw, document::Format::Jsonc)?.value)
}
fn merge(base: &mut Value, over: Value) {
    if let (Some(a), Some(b)) = (base.as_object_mut(), over.as_object()) {
        for (k, v) in b {
            if let Some(old) = a.get_mut(k) {
                merge(old, v.clone())
            } else {
                a.insert(k.clone(), v.clone());
            }
        }
    } else {
        *base = over
    }
}
#[derive(Clone, Debug, PartialEq, Eq)]
pub(super) struct Stamp {
    pub(super) dev: u64,
    pub(super) ino: u64,
    pub(super) mode: u32,
    pub(super) modified: SystemTime,
}
pub(super) struct Directory {
    pub(super) path: PathBuf,
    pub(super) file: File,
    pub(super) missing: Vec<OsString>,
}
pub(super) fn cname(name: &std::ffi::OsStr) -> Result<CString, Code> {
    CString::new(name.as_encoded_bytes()).map_err(|_| Code::ConfigInvalid)
}
pub(super) fn open_at(
    dir: &File,
    name: &std::ffi::OsStr,
    flags: i32,
    mode: u32,
) -> std::io::Result<File> {
    let name =
        CString::new(name.as_encoded_bytes()).map_err(|_| std::io::ErrorKind::InvalidInput)?;
    let fd = unsafe {
        libc::openat(
            dir.as_raw_fd(),
            name.as_ptr(),
            flags | libc::O_NOFOLLOW | libc::O_CLOEXEC | libc::O_NONBLOCK,
            mode,
        )
    };
    if fd < 0 {
        Err(std::io::Error::last_os_error())
    } else {
        Ok(unsafe { File::from_raw_fd(fd) })
    }
}
// An ACL cannot be preserved by a mode-only atomic replacement. Reject it at
// read/preview and again immediately before publication. macOS exposes ACLs
// through libSystem rather than the protected ACL extended attribute.
pub(super) fn reject_acl(file: &File) -> Result<(), Code> {
    #[cfg(target_os = "macos")]
    {
        unsafe extern "C" {
            fn acl_get_fd(fd: libc::c_int) -> *mut libc::c_void;
            fn acl_get_entry(
                acl: *mut libc::c_void,
                entry_id: libc::c_int,
                entry: *mut *mut libc::c_void,
            ) -> libc::c_int;
            fn acl_free(object: *mut libc::c_void) -> libc::c_int;
        }
        const ACL_FIRST_ENTRY: libc::c_int = 0;
        let acl = unsafe { acl_get_fd(file.as_raw_fd()) };
        if acl.is_null() {
            return Ok(());
        }
        let mut entry = std::ptr::null_mut();
        let found = unsafe { acl_get_entry(acl, ACL_FIRST_ENTRY, &mut entry) };
        unsafe {
            acl_free(acl);
        }
        if found == 0 {
            return Err(Code::OpencodeUnsupported);
        }
        if found != 1 {
            return Err(Code::ConfigUnreadable);
        }
    }
    #[cfg(not(target_os = "macos"))]
    let _ = file;
    Ok(())
}
impl Directory {
    pub(super) fn open(path: &Path) -> Result<Self, Code> {
        // macOS's fixed system /var alias is normalized without following caller-controlled links.
        let path = if let Ok(rest) = path.strip_prefix("/var") {
            Path::new("/private/var").join(rest)
        } else {
            path.to_owned()
        };
        if !path.is_absolute() {
            return Err(Code::ConfigInvalid);
        }
        let mut file = File::open("/").map_err(|_| Code::Io)?;
        let mut missing = Vec::new();
        for component in path.components().skip(1) {
            let std::path::Component::Normal(name) = component else {
                return Err(Code::ConfigInvalid);
            };
            if !missing.is_empty() {
                missing.push(name.to_owned());
                continue;
            }
            match open_at(&file, name, libc::O_RDONLY | libc::O_DIRECTORY, 0) {
                Ok(next) => file = next,
                Err(e) if e.kind() == std::io::ErrorKind::NotFound => missing.push(name.to_owned()),
                Err(_) => return Err(Code::ConfigUnreadable),
            }
        }
        Ok(Self {
            path,
            file,
            missing,
        })
    }
    pub(super) fn validate(&self) -> Result<(), Code> {
        let current = Self::open(&self.path)?;
        let a = self.file.metadata().map_err(|_| Code::Io)?;
        let b = current.file.metadata().map_err(|_| Code::Io)?;
        if a.dev() != b.dev() || a.ino() != b.ino() || current.missing != self.missing {
            return Err(Code::ConfigInvalid);
        }
        Ok(())
    }
    pub(in crate::opencode) fn identity(&self) -> Result<undo::DirectoryIdentity, Code> {
        let metadata = self.file.metadata().map_err(|_| Code::Io)?;
        Ok(undo::DirectoryIdentity {
            dev: metadata.dev(),
            ino: metadata.ino(),
        })
    }
    pub(super) fn create(&self) -> Result<Self, Code> {
        self.validate()?;
        let mut file = self.file.try_clone().map_err(|_| Code::Io)?;
        for name in &self.missing {
            let name_c = cname(name)?;
            if unsafe { libc::mkdirat(file.as_raw_fd(), name_c.as_ptr(), 0o700) } != 0 {
                return Err(Code::Io);
            }
            let created = stat_at(&file, name).map_err(|_| Code::Io)?;
            // Persist each new directory entry in its parent before descending.
            // Syncing only the final child cannot make missing ancestors durable.
            file.sync_all().map_err(|_| Code::Io)?;
            undo::fault("create_parent_sync")?;
            let next = open_at(&file, name, libc::O_RDONLY | libc::O_DIRECTORY, 0)
                .map_err(|_| Code::Io)?;
            let opened = next.metadata().map_err(|_| Code::Io)?;
            if opened.dev() != created.st_dev as u64
                || opened.ino() != created.st_ino
                || opened.uid() != unsafe { libc::getuid() }
                || opened.mode() & 0o777 != 0o700
            {
                return Err(Code::OpencodeConflict);
            }
            reject_acl(&next)?;
            file = next;
        }
        Ok(Self {
            path: self.path.clone(),
            file,
            missing: vec![],
        })
    }
    pub(super) fn read(&self, name: &str) -> Result<Option<(Vec<u8>, Stamp)>, Code> {
        self.validate()?;
        reject_acl(&self.file)?;
        if !self.missing.is_empty() {
            return Ok(None);
        }
        let f = match open_at(&self.file, name.as_ref(), libc::O_RDONLY, 0) {
            Ok(f) => f,
            Err(e) if e.kind() == std::io::ErrorKind::NotFound => return Ok(None),
            Err(_) => return Err(Code::ConfigUnreadable),
        };
        reject_acl(&f)?;
        read_file(f)
    }
}
/// A directory already verified to exist and walkable without following any
/// user-controlled symlink component. Export sinks keep this bound descriptor
/// for every relative operation so a parent rename cannot redirect a write into
/// a replacement directory.
pub(crate) struct BoundDirectory(Directory);

pub(crate) fn bind_existing(path: &Path) -> Result<BoundDirectory, Code> {
    let directory = Directory::open(path)?;
    if !directory.missing.is_empty() {
        return Err(Code::ExportUnavailable);
    }
    directory
        .file
        .metadata()
        .map_err(|_| Code::ExportUnavailable)?;
    Ok(BoundDirectory(directory))
}

fn stat_at(dir: &File, name: &OsStr) -> std::io::Result<libc::stat> {
    let name = CString::new(name.as_encoded_bytes())
        .map_err(|_| std::io::Error::from(std::io::ErrorKind::InvalidInput))?;
    let mut stat: libc::stat = unsafe { std::mem::zeroed() };
    let result = unsafe {
        libc::fstatat(
            dir.as_raw_fd(),
            name.as_ptr(),
            &mut stat,
            libc::AT_SYMLINK_NOFOLLOW,
        )
    };
    if result == 0 {
        Ok(stat)
    } else {
        Err(std::io::Error::last_os_error())
    }
}

fn owned_regular(file: &File) -> Result<(), Code> {
    let metadata = file.metadata().map_err(|_| Code::Io)?;
    if !metadata.is_file()
        || metadata.uid() != unsafe { libc::getuid() }
        || metadata.mode() & 0o777 != 0o600
    {
        return Err(Code::ExportUnavailable);
    }
    Ok(())
}

impl BoundDirectory {
    #[cfg(test)]
    pub(crate) fn path(&self) -> &Path {
        &self.0.path
    }

    pub(crate) fn open_exclusive(&self, name: &OsStr) -> Result<File, Code> {
        self.verify_identity()?;
        let file = open_at(
            &self.0.file,
            name,
            libc::O_WRONLY | libc::O_CREAT | libc::O_EXCL,
            0o600,
        )
        .map_err(|error| {
            if error.kind() == std::io::ErrorKind::AlreadyExists {
                Code::ExportTargetExists
            } else {
                Code::Io
            }
        })?;
        let result = (|| {
            file.set_permissions(fs::Permissions::from_mode(0o600))
                .map_err(|_| Code::Io)?;
            owned_regular(&file)
        })();
        if let Err(code) = result {
            let _ = self.unlink_owned(name, &file);
            return Err(code);
        }
        Ok(file)
    }

    pub(crate) fn verify_identity(&self) -> Result<(), Code> {
        self.0.validate().map_err(|_| Code::ExportTargetChanged)
    }

    pub(crate) fn entry_exists(&self, name: &OsStr) -> Result<bool, Code> {
        self.verify_identity()?;
        match stat_at(&self.0.file, name) {
            Ok(_) => Ok(true),
            Err(error) if error.kind() == std::io::ErrorKind::NotFound => Ok(false),
            Err(_) => Err(Code::Io),
        }
    }

    pub(crate) fn publish_noreplace(
        &self,
        temp: &OsStr,
        target: &OsStr,
        expected: &File,
    ) -> Result<(), Code> {
        self.verify_identity()?;
        owned_regular(expected)?;
        let expected_meta = expected.metadata().map_err(|_| Code::Io)?;
        let temp_stat = match stat_at(&self.0.file, temp) {
            Ok(stat) => stat,
            Err(error) if error.kind() == std::io::ErrorKind::NotFound => {
                return Err(Code::ExportTargetChanged)
            }
            Err(_) => return Err(Code::Io),
        };
        if temp_stat.st_dev as u64 != expected_meta.dev()
            || temp_stat.st_ino as u64 != expected_meta.ino()
        {
            return Err(Code::ExportTargetChanged);
        }
        match stat_at(&self.0.file, target) {
            Ok(_) => return Err(Code::ExportTargetExists),
            Err(error) if error.kind() == std::io::ErrorKind::NotFound => {}
            Err(_) => return Err(Code::Io),
        }
        self.verify_identity()?;
        let temp_c = cname(temp)?;
        let target_c = cname(target)?;
        // linkat is the no-replace publication primitive: it fails if the
        // target exists, unlike rename which would silently replace it.
        let linked = unsafe {
            libc::linkat(
                self.0.file.as_raw_fd(),
                temp_c.as_ptr(),
                self.0.file.as_raw_fd(),
                target_c.as_ptr(),
                0,
            )
        };
        if linked != 0 {
            let error = std::io::Error::last_os_error();
            return Err(if error.kind() == std::io::ErrorKind::AlreadyExists {
                Code::ExportTargetExists
            } else {
                Code::Io
            });
        }
        let published = stat_at(&self.0.file, target);
        let identity = self.verify_identity();
        if published.is_err() || identity.is_err() {
            let _ = self.unlink_owned(target, expected);
            return Err(Code::ExportTargetChanged);
        }
        let published = published.unwrap();
        if published.st_dev as u64 != expected_meta.dev()
            || published.st_ino as u64 != expected_meta.ino()
        {
            let _ = self.unlink_owned(target, expected);
            return Err(Code::ExportTargetChanged);
        }
        // The target shares this exact inode; the temporary name is no longer
        // needed. If it was replaced concurrently, unlink_owned refuses to
        // delete an unrelated file.
        let _ = self.unlink_owned(temp, expected);
        if self.verify_identity().is_err() {
            let _ = self.unlink_owned(target, expected);
            return Err(Code::ExportTargetChanged);
        }
        match stat_at(&self.0.file, target) {
            Ok(stat)
                if stat.st_dev as u64 == expected_meta.dev()
                    && stat.st_ino == expected_meta.ino()
                    && stat.st_uid == unsafe { libc::getuid() }
                    && stat.st_mode & 0o777 == 0o600 =>
            {
                Ok(())
            }
            _ => Err(Code::ExportTargetChanged),
        }
    }

    pub(crate) fn unlink_owned(&self, name: &OsStr, expected: &File) -> Result<(), Code> {
        let metadata = expected.metadata().map_err(|_| Code::Io)?;
        if !metadata.is_file() || metadata.uid() != unsafe { libc::getuid() } {
            return Err(Code::ExportTargetChanged);
        }
        let stat = match stat_at(&self.0.file, name) {
            Ok(stat) => stat,
            Err(error) if error.kind() == std::io::ErrorKind::NotFound => return Ok(()),
            Err(_) => return Err(Code::Io),
        };
        if stat.st_dev as u64 != metadata.dev()
            || stat.st_ino as u64 != metadata.ino()
            || stat.st_uid != unsafe { libc::getuid() }
            || stat.st_mode & 0o777 != 0o600
        {
            return Err(Code::ExportTargetChanged);
        }
        let name = cname(name)?;
        if unsafe { libc::unlinkat(self.0.file.as_raw_fd(), name.as_ptr(), 0) } != 0 {
            return Err(Code::Io);
        }
        Ok(())
    }
}

pub(super) fn read(path: &Path) -> Result<Option<(Vec<u8>, Stamp)>, Code> {
    let dir = Directory::open(path.parent().ok_or(Code::ConfigInvalid)?)?;
    dir.read(
        path.file_name()
            .and_then(|s| s.to_str())
            .ok_or(Code::ConfigInvalid)?,
    )
}
pub(super) fn read_file(f: File) -> Result<Option<(Vec<u8>, Stamp)>, Code> {
    let m = f.metadata().map_err(|_| Code::Io)?;
    if !m.is_file() || m.uid() != unsafe { libc::getuid() } {
        return Err(Code::ConfigUnreadable);
    }
    let stamp = Stamp {
        dev: m.dev(),
        ino: m.ino(),
        mode: m.mode(),
        modified: m.modified().map_err(|_| Code::Io)?,
    };
    let mut raw = vec![];
    f.take((LIMIT + 1) as u64)
        .read_to_end(&mut raw)
        .map_err(|_| Code::Io)?;
    if raw.len() > LIMIT {
        return Err(Code::TooLarge);
    }
    Ok(Some((raw, stamp)))
}
// OpenCode normalizes each source before layering JSONC over JSON. In v2 a
// native entry replaces the same legacy entry within that source, rather than
// inheriting its fields. Both router names are projected into one canonical
// shape so the checker can verify the new entry, the kept legacy entry, or both.
// Keep file references literal throughout this check.
fn canonical_router_entry(value: &Value, native: bool) -> Result<Value, Code> {
    let mut value = value.clone();
    let object = value.as_object_mut().ok_or(Code::ConfigInvalid)?;
    if native {
        // Only settings are meaningful in the native v2 provider entry.
        object.remove("options");
        if let Some(settings) = object.remove("settings") {
            object.insert("options".into(), settings);
        }
    } else if let Some(options) = object.get_mut("options").and_then(Value::as_object_mut) {
        // The v1 shape keeps headers under options; the checker reads the
        // canonical top-level headers for either version.
        if let Some(headers) = options.remove("headers") {
            object.insert("headers".into(), headers);
        }
    }
    Ok(value)
}
fn check_projection(tree: Value, version: Version) -> Result<Value, Code> {
    if version == Version::V1 {
        return Ok(tree);
    }
    let mut provider = serde_json::Map::new();
    for id in ROUTER_PROVIDERS {
        if let Some(native) = tree["providers"].get(id) {
            provider.insert(id.into(), canonical_router_entry(native, true)?);
        } else if let Some(legacy) = tree["provider"].get(id) {
            provider.insert(id.into(), canonical_router_entry(legacy, false)?);
        }
    }
    let mut result = serde_json::json!({});
    if !provider.is_empty() {
        result["provider"] = Value::Object(provider);
    }
    let mut agents = tree["agent"].as_object().cloned().unwrap_or_default();
    if let Some(native) = tree["agents"].as_object() {
        agents.extend(native.clone());
    }
    result["agent"] = Value::Object(agents);
    Ok(result)
}
struct CheckCore<'a> {
    addr: &'a str,
    // Filtered conversation models from Core's integrate fragment. None means
    // discovery failed, so route membership is unknown rather than empty.
    routes: Option<BTreeSet<String>>,
    snapshot: Option<&'a Value>,
}
#[cfg(test)]
fn legacy_check_snapshot(routes: &[String]) -> Value {
    let endpoints: Vec<_> = routes
        .iter()
        .map(|id| serde_json::json!({"id": id, "context_limit": 200000, "output_limit": 100000}))
        .collect();
    serde_json::json!({"endpoints": endpoints})
}
#[cfg(test)]
fn check_routes(routes: &[String]) -> Option<BTreeSet<String>> {
    Some(routes.iter().cloned().collect())
}
#[cfg(test)]
fn inspect_dir(
    dir: &Path,
    addr: Option<&str>,
    state: &Path,
    routes: &[String],
    version: Version,
) -> Check {
    let snapshot = legacy_check_snapshot(routes);
    let core = addr.map(|addr| CheckCore {
        addr,
        routes: check_routes(routes),
        snapshot: Some(&snapshot),
    });
    inspect_sources(dir, None, core, state, None, version, "1")
}

// The only pre-rename token reference this App can recognize is the old
// default state directory. A custom state path is not migrated, so its token
// reference must not be mistaken for the retired default one.
pub(super) fn legacy_default_token(store: &SettingsStore) -> Option<String> {
    let paths = store.core_paths().ok()?;
    let default_state = crate::paths::data_root(store.home()).join("state");
    if paths.state != default_state {
        return None;
    }
    Some(format!(
        "{{file:{}/data-token}}",
        crate::paths::legacy_data_root(store.home())
            .join("state")
            .display()
    ))
}

fn inspect_sources(
    dir: &Path,
    selected: Option<&str>,
    core: Option<CheckCore<'_>>,
    state: &Path,
    legacy_token: Option<&str>,
    version: Version,
    generation: &str,
) -> Check {
    let mut c = Check {
        state: "absent",
        reason: "没有接入".into(),
        details: vec![],
        shadow: false,
        evidence: None,
        target: Target {
            path: dir.join(selected.unwrap_or("opencode.json")),
            is_default: selected.is_none(),
            chosen: selected.is_some(),
            missing: false,
            generation: generation.into(),
        },
    };
    let parsed = (|| {
        let mut result = serde_json::json!({});
        let names = selected.map_or_else(
            || vec!["opencode.json", "opencode.jsonc"],
            |name| vec![name],
        );
        for name in names {
            if let Some((raw, _)) = read(&dir.join(name))? {
                let v = if selected.is_some() {
                    document::parse(&raw, format_for_name(name))?.value
                } else {
                    jsonc(&raw)?
                };
                if !v.is_object() {
                    return Err(Code::ConfigInvalid);
                }
                let v = check_projection(v, version)?;
                if name == "opencode.jsonc" {
                    c.shadow = ROUTER_PROVIDERS
                        .iter()
                        .any(|id| v["provider"].get(id).is_some())
                }
                merge(&mut result, v);
            }
        }
        Ok::<_, Code>(result)
    })();
    let Ok(tree) = parsed else {
        c.state = "error";
        c.reason = "读不懂这个文件".into();
        return c;
    };
    let entries: Vec<_> = ROUTER_PROVIDERS
        .iter()
        .filter_map(|id| tree["provider"].get(id).map(|entry| (*id, entry)))
        .collect();
    let Some((_, primary)) = entries.first().copied() else {
        return c;
    };
    if entries.iter().any(|(_, entry)| !entry.is_object()) {
        c.state = "error";
        c.reason = "读不懂这个文件".into();
        return c;
    }
    let addr = core.as_ref().map(|core| core.addr);
    let mut target_routes = core
        .as_ref()
        .and_then(|core| core.routes.as_ref())
        .map(|routes| routes.iter().cloned().collect::<Vec<_>>())
        .unwrap_or_default();
    target_routes.sort();
    c.evidence = Some(CheckEvidence {
        version: if version == Version::V1 { "1" } else { "2" },
        checked_at: SystemTime::now()
            .duration_since(UNIX_EPOCH)
            .unwrap_or_default()
            .as_millis()
            .min(u64::MAX as u128) as u64,
        provider_fingerprint: observation_fingerprint(&fingerprint_projection(primary, version)),
        core_target_fingerprint: observation_fingerprint(&serde_json::json!([addr, target_routes])),
        configuration_matches: false,
    });

    let prefix = |id: &str| {
        if entries.len() > 1 {
            format!("{id}: ")
        } else {
            String::new()
        }
    };
    let canonical_present = entries.iter().any(|(id, _)| *id == ROUTER_PROVIDER);
    let mut hard = Vec::new();
    let mut notes = Vec::new();
    for (id, local) in &entries {
        let prefix = prefix(id);
        if canonical_present && *id != ROUTER_PROVIDER {
            // Pre-rename entries remain readable input. Once the canonical
            // entry exists they are not part of the live integration and must
            // not make it look stale or writable.
            notes.push(format!("{prefix}迁移前条目 {id} 保留只读，不再同步"));
            continue;
        }
        if let Some(core) = &core {
            if let Some(expected) = core.routes.as_ref() {
                let models: BTreeSet<_> = local["models"]
                    .as_object()
                    .map(|m| m.keys().cloned().collect())
                    .unwrap_or_default();
                for route in expected.difference(&models) {
                    hard.push(format!("{prefix}缺少路由 {route}"))
                }
                for route in models.difference(expected) {
                    hard.push(format!("{prefix}多出路由 {route}"))
                }
                if local["options"]["baseURL"].as_str() != Some(&format!("http://{}/v1", core.addr))
                {
                    hard.push(format!("{prefix}地址和当前 Core 不一致"))
                }
                let api_key = local["options"]["apiKey"].as_str();
                if api_key != Some(format!("{{file:{}/data-token}}", state.display()).as_str()) {
                    if legacy_token.is_some() && api_key == legacy_token {
                        hard.push(format!(
                            "{prefix}token 文件引用仍指向迁移前的旧默认目录；预览接入会写入 sluice 并保留旧条目，确认写入后再核对"
                        ))
                    } else {
                        hard.push(format!(
                            "{prefix}token 文件引用和当前 Core 不一致；自选路径请确认它指向当前 Core 的 data-token"
                        ))
                    }
                }
                match core.snapshot {
                    Some(snapshot)
                        if *expected == models
                            && editor::check_limits(local, snapshot).is_err() =>
                    {
                        hard.push(format!(
                            "{prefix}模型限额和当前 Core 不一致；请重新预览接入配置"
                        ));
                    }
                    None => hard.push(format!("{prefix}无法核对当前 Core 的模型限额")),
                    _ => {}
                }
            } else {
                notes.push(format!(
                    "{prefix}无法核对当前 Core 的接入模型；请确认 Core 正在运行后重新检查"
                ));
            }
        }
        let headers = router_headers(local, version);
        let markers: Vec<_> = headers
            .as_object()
            .map(|m| {
                m.iter()
                    .filter(|(k, _)| k.eq_ignore_ascii_case("X-ModelRouter-Client"))
                    .collect()
            })
            .unwrap_or_default();
        let invalid = (!headers.is_null() && !headers.is_object())
            || markers.len() > 1
            || markers
                .first()
                .is_some_and(|(_, v)| v.as_str() != Some("opencode"));
        if invalid {
            hard.push(format!(
                "{prefix}客户端标记无效或重复，Core 会拒绝请求；请重新预览接入配置"
            ));
        } else if markers.is_empty() {
            notes.push(format!(
                "{prefix}旧接入未带客户端标记；可重新预览接入以观察标记流量"
            ));
        }
    }
    let differences = hard.len();
    let legacy_only = !canonical_present;
    if legacy_only {
        let ids = entries
            .iter()
            .map(|(id, _)| *id)
            .collect::<Vec<_>>()
            .join("、");
        notes.push(format!(
            "检测到旧 provider {ids}；预览接入会新增 sluice、保留旧条目只读，不再写回旧别名"
        ));
    }
    if let Some(evidence) = c.evidence.as_mut() {
        evidence.configuration_matches = addr.is_some() && differences == 0;
    }
    c.details.extend(hard);
    c.details.extend(notes);

    let mut agents = 0;
    if let Some(map) = tree["agent"].as_object() {
        for (name, value) in map {
            let route = value["model"].as_str().and_then(|model| {
                ROUTER_PROVIDERS
                    .iter()
                    .find_map(|id| model.strip_prefix(&format!("{id}/")))
            });
            if let Some(route) = route {
                let route = if version == Version::V2 {
                    route.split('#').next().unwrap_or(route)
                } else {
                    route
                };
                c.details.push(format!("agent {name} → {route}"));
                agents += 1;
            }
        }
    }
    c.state = if addr.is_none() {
        "absent"
    } else if differences == 0 && !legacy_only {
        "good"
    } else {
        "caution"
    };
    c.reason = if addr.is_none() {
        "已接入；Core 未连接，尚未核对地址和路由".into()
    } else if differences == 0 && legacy_only {
        format!(
            "检测到旧 provider {}；预览接入可升级到 sluice",
            entries
                .iter()
                .map(|(id, _)| *id)
                .collect::<Vec<_>>()
                .join("、")
        )
    } else if differences == 0 {
        if entries.len() > 1 {
            format!("已接入（sluice；旧 provider 保留只读），{agents} 个 agent 在用")
        } else {
            format!("已接入，{agents} 个 agent 在用")
        }
    } else {
        c.details[..differences].join("；")
    };
    if selected.is_some() {
        if c.state == "good" {
            c.state = "caution";
            c.reason = "所选文件配置匹配；OpenCode 加载状态未确认".into();
        }
        c.details
            .push("这里只检查所选文件；是否生效取决于 OpenCode 的配置加载位置。".into());
    }
    c
}
#[cfg(test)]
fn patch(
    raw: &[u8],
    provider: &Value,
    version: Version,
    format: document::Format,
) -> Result<Vec<u8>, Code> {
    if !provider.is_object() {
        return Err(Code::ConfigInvalid);
    }
    let current = document::parse(raw, format)?;
    let merged = editor::merge_provider(
        &current.value,
        provider,
        version,
        editor::EntryOwnership::Proven,
    )?;
    apply_merged(raw, format, &merged)
}

fn apply_merged(
    raw: &[u8],
    format: document::Format,
    merged: &[undo::UndoField],
) -> Result<Vec<u8>, Code> {
    let changes: Vec<_> = merged
        .iter()
        .map(|change| document::FieldChange {
            path: change.path.clone(),
            value: change.after.clone(),
        })
        .collect();
    document::apply(raw, format, &changes)
}

// One calculation for preview and publication: both start from the same parsed
// file, use editor::merge_provider, and apply only those approved leaves, so a
// preserved runtime, include, or compatibility member cannot be shown as
// replaced. Lines contain only approved field labels and redacted after-values,
// never the raw provider or file contents.
// Previewed bytes, the approved leaves that produced them, and display lines.
type ProviderPreview = (Vec<u8>, Vec<undo::UndoField>, Vec<String>);

fn provider_preview(
    old: Option<&(Vec<u8>, Stamp)>,
    provider: &Value,
    version: Version,
    key: &str,
    format: document::Format,
    ownership: editor::EntryOwnership,
) -> Result<ProviderPreview, Code> {
    if !provider.is_object() {
        return Err(Code::ConfigInvalid);
    }
    let current = match old {
        Some((raw, _)) => document::parse(raw, format)?.value,
        None => serde_json::json!({}),
    };
    let merged = editor::merge_provider(&current, provider, version, ownership)?;
    let mut fields = merged.clone();
    let next = match old {
        Some((raw, _)) => apply_merged(raw, format, &merged)?,
        None => {
            // A created file must undo back to empty and must contain only the
            // leaves this merge owns: keep the schema preamble inside the
            // journaled change set, and derive the bytes from those same leaves
            // instead of serializing extra candidate members.
            fields.insert(
                0,
                undo::UndoField {
                    path: vec!["$schema".into()],
                    before: None,
                    after: Some(Value::String(editor::SCHEMA_URL.into())),
                },
            );
            apply_merged(b"{}", format, &fields)?
        }
    };
    let header = if old.is_some() {
        let verb = if current[key].get(ROUTER_PROVIDER).is_some() {
            "更新"
        } else {
            "新增"
        };
        format!(
            "- 将{verb} {key}.{ROUTER_PROVIDER}；迁移前 provider 保留只读、不再写回，旧值不显示"
        )
    } else {
        format!("- 将写入 {key}.{ROUTER_PROVIDER}；其他成员保留，旧值不显示")
    };
    let lines = std::iter::once(header)
        .chain(editor::preview_lines(&merged))
        .collect();
    Ok((next, fields, lines))
}

fn directory(store: &SettingsStore) -> Result<PathBuf, Code> {
    #[cfg(debug_assertions)]
    if let Some(guard) = store.lifecycle()? {
        return Ok(guard.root().join("opencode-config"));
    }
    #[cfg(debug_assertions)]
    if let Some(path) = std::env::var_os("MODELROUTER_OPENCODE_CONFIG_DIR") {
        let path = PathBuf::from(path);
        if !path.is_absolute() {
            return Err(Code::SettingsInvalid);
        }
        return Ok(path);
    }
    Ok(store.home().join(".config/opencode"))
}
pub(super) fn generation(s: &Value) -> Value {
    serde_json::json!([
        s["server_epoch"],
        s["config_revision"],
        s["core"],
        s["settings"]
    ])
}
struct Prepared {
    path: PathBuf,
    target: Target,
    directory: Directory,
    old: Option<(Vec<u8>, Stamp)>,
    next: Vec<u8>,
    fields: Vec<undo::UndoField>,
    version: Version,
    ownership: editor::EntryOwnership,
    candidate: Value,
    settings: Settings,
    paths: crate::paths::CorePaths,
    generation: Value,
    sibling: Option<editor::SiblingGuard>,
}
struct PlanState {
    serial: u64,
    generation: u64,
    prepared: Option<Prepared>,
    selected: Option<PathBuf>,
    chosen: bool,
    missing: bool,
    // Set only by an explicit choice in this session. The provider-only and
    // managed flows require it, exactly as before persistence existed.
    session_chosen: bool,
    // Only a save destination that was absent at selection has a creation grant.
    creation_allowed: bool,
    // A persisted choice is restored only for the ordinary model editor. The
    // provider-only and managed flows keep their original in-session consent,
    // so a remembered path (even a missing one) cannot widen their authority or
    // recreate a file that disappeared.
    editor_restored: bool,
    pub(super) editor: editor::State,
}
impl Default for PlanState {
    fn default() -> Self {
        Self {
            serial: 0,
            generation: 1,
            prepared: None,
            selected: None,
            chosen: false,
            missing: false,
            session_chosen: false,
            creation_allowed: false,
            editor_restored: false,
            editor: editor::State::default(),
        }
    }
}
#[derive(Default)]
pub struct Plans(Mutex<PlanState>);
impl PlanState {
    fn select(
        &mut self,
        path: Option<PathBuf>,
        chosen: bool,
        allow_create: bool,
    ) -> Result<(), Code> {
        if let Some(path) = &path {
            json_name(path)?;
        }
        let serial = self.serial.checked_add(1).ok_or(Code::Io)?;
        let generation = self.generation.checked_add(1).ok_or(Code::Io)?;
        self.serial = serial;
        self.generation = generation;
        self.prepared = None;
        self.creation_allowed = allow_create
            && path
                .as_ref()
                .is_some_and(|path| matches!(read(path), Ok(None)));
        self.selected = path;
        self.chosen = chosen;
        self.missing = false;
        self.session_chosen = chosen;
        self.editor_restored = true;
        self.editor.invalidate();
        Ok(())
    }
    // target() derives the startup fallback from selected=None for display only.
    // Only an explicit target action, or the persisted choice restored into the
    // ordinary editor, authorizes reads.
    fn read_allowed(&self) -> bool {
        self.selected.is_some()
    }
    // Provider-only and managed authority is unchanged by persistence: only a
    // choice made in this session counts.
    fn session_read_allowed(&self) -> bool {
        self.session_chosen
    }
    // The ordinary editor's restore. It runs once and applies the persisted
    // choice (including a missing file, which stays an explicit `missing`
    // target rather than a default fallback).
    fn restore_editor(&mut self, store: &SettingsStore) -> Result<(), Code> {
        if self.editor_restored {
            return Ok(());
        }
        self.editor_restored = true;
        let Some(path) = store.opencode_target_path()? else {
            return Ok(());
        };
        json_name(&path)?;
        let missing = !matches!(read(&path), Ok(Some(_)));
        self.selected = Some(path);
        self.chosen = true;
        self.missing = missing;
        self.session_chosen = false;
        Ok(())
    }
    // The provider-only and managed flows see only an in-session selection.
    // Their startup target is display-only, exactly as before persistence.
    fn target_for_display(&self, store: &SettingsStore) -> Result<Target, Code> {
        let default = default_target_path(store)?;
        let path = if self.session_chosen {
            self.selected.clone().unwrap_or_else(|| default.clone())
        } else {
            default.clone()
        };
        json_name(&path)?;
        Ok(Target {
            is_default: path == default,
            chosen: self.session_chosen,
            missing: self.session_chosen && self.missing,
            path,
            generation: self.generation.to_string(),
        })
    }
    fn provider_target(&self, store: &SettingsStore) -> Result<Target, Code> {
        if !self.session_read_allowed() {
            return Err(Code::OpencodeSelectionRequired);
        }
        self.target_for_display(store)
    }
    fn observe_selected_file(&mut self, present: bool) -> Result<(), Code> {
        if present {
            self.creation_allowed = false;
        } else if !self.creation_allowed {
            return Err(Code::OpencodeTargetMissing);
        }
        Ok(())
    }
    fn publish_selected<T>(
        &mut self,
        publish: impl FnOnce() -> Result<T, Code>,
    ) -> Result<T, Code> {
        let result = publish();
        // A recovery error can also mean the file was published before the
        // journal completed. Do not reopen a creation grant in that case.
        if result.is_ok() || matches!(result, Err(Code::OpencodeRecoveryRequired)) {
            self.creation_allowed = false;
        }
        result
    }
    fn target_for_editor(&mut self, store: &SettingsStore) -> Result<Target, Code> {
        self.restore_editor(store)?;
        let default = default_target_path(store)?;
        let path = self.selected.clone().unwrap_or_else(|| default.clone());
        json_name(&path)?;
        Ok(Target {
            is_default: path == default,
            chosen: self.chosen,
            missing: self.missing,
            path,
            generation: self.generation.to_string(),
        })
    }
    fn target_for_route_protocols(&self, store: &SettingsStore) -> Result<(u64, PathBuf), Code> {
        // Use the editor's authority without restoring or changing editor state.
        let path = if self.editor_restored {
            self.selected.clone().filter(|_| self.chosen)
        } else {
            store.opencode_target_path()?
        };
        Ok((
            self.generation,
            path.ok_or(Code::OpencodeSelectionRequired)?,
        ))
    }
}
fn default_target_path(store: &SettingsStore) -> Result<PathBuf, Code> {
    let path = directory(store)?.join("opencode.json");
    json_name(&path)?;
    Ok(path)
}
fn preset_target(action: TargetAction, store: &SettingsStore) -> Result<Option<PathBuf>, Code> {
    match action {
        TargetAction::Default => Ok(Some(default_target_path(store)?)),
        TargetAction::Open | TargetAction::Choose | TargetAction::Remembered => Ok(None),
    }
}
#[derive(Serialize)]
pub struct Preview {
    id: u64,
    path: PathBuf,
    lines: Vec<String>,
}
#[tauri::command]
pub async fn opencode_target(
    app: tauri::AppHandle,
    action: TargetAction,
) -> Result<Option<Target>, Code> {
    let store = app.state::<Arc<SettingsStore>>();
    let _operation = store.reserve()?;
    let plans = app.state::<Plans>();
    if matches!(action, TargetAction::Remembered) {
        return Ok(Some(
            plans
                .0
                .lock()
                .map_err(|_| Code::Io)?
                .target_for_editor(&store)?,
        ));
    }
    let path = match preset_target(action, &store)? {
        Some(path) => path,
        None => {
            let initial = plans
                .0
                .lock()
                .map_err(|_| Code::Io)?
                .target_for_display(&store)?
                .path;
            let mode = match action {
                TargetAction::Open => PickerMode::OpenExisting,
                _ => PickerMode::SaveDestination,
            };
            let Some(path) = choose_config_file(&app, initial, mode).await? else {
                return Ok(None);
            };
            json_name(&path)?;
            path
        }
    };
    store.set_opencode_target_path(&path)?;
    let mut plans = plans.0.lock().map_err(|_| Code::Io)?;
    plans.select(Some(path), true, !matches!(action, TargetAction::Open))?;
    Ok(Some(plans.target_for_display(&store)?))
}
#[tauri::command]
pub async fn opencode_check(
    settings: tauri::State<'_, Arc<SettingsStore>>,
    plans: tauri::State<'_, Plans>,
    core: tauri::State<'_, Arc<CoreManager>>,
    data_addr: Option<String>,
    version: Option<Version>,
) -> Result<Check, Code> {
    if data_addr
        .as_ref()
        .is_some_and(|a| !a.starts_with("127.0.0.1:"))
    {
        return Err(Code::ConfigInvalid);
    }
    let target = plans
        .0
        .lock()
        .map_err(|_| Code::Io)?
        .target_for_display(&settings)?;
    if !target.chosen {
        return Ok(unselected_check(target));
    }
    let paths = settings.core_paths()?;
    let version = version.unwrap_or_default();
    let routes = data_addr.as_deref().and_then(|_| {
        core.integrate_reserved(&settings, version)
            .ok()
            .and_then(|fragment| editor::routes_from_fragment(&fragment))
    });
    let snapshot = match data_addr.as_deref() {
        Some(addr) => services::json(&paths, "/api/v3/snapshot")
            .await
            .ok()
            .filter(|s| {
                s["settings"]["config_path"].as_str() == paths.config.to_str()
                    && s["settings"]["data_addr"].as_str() == Some(addr)
            }),
        None => None,
    };
    let core = data_addr.as_deref().map(|addr| CheckCore {
        addr,
        routes,
        snapshot: snapshot.as_ref(),
    });
    let legacy_token = legacy_default_token(&settings);
    inspect_authorized(
        &target,
        core,
        &paths.state,
        legacy_token.as_deref(),
        version,
    )
}

// Display-only check before a session selection. It never opens any file.
fn unselected_check(target: Target) -> Check {
    Check {
        state: "absent",
        reason: "尚未选择配置文件；不会读取默认文件".into(),
        details: vec!["选择一个 JSON/JSONC 文件后才会读取它".into()],
        shadow: false,
        evidence: None,
        target,
    }
}

// Read exactly the authorized file. The default path's sibling JSONC and the
// two startup default names are never opened on the user's behalf.
fn inspect_authorized(
    target: &Target,
    core: Option<CheckCore<'_>>,
    state: &Path,
    legacy_token: Option<&str>,
    version: Version,
) -> Result<Check, Code> {
    let mut check = inspect_sources(
        target.path.parent().ok_or(Code::ConfigInvalid)?,
        Some(json_name(&target.path)?),
        core,
        state,
        legacy_token,
        version,
        &target.generation,
    );
    check.target = target.clone();
    Ok(check)
}
#[tauri::command]
pub async fn opencode_preview(
    app: tauri::AppHandle,
    version: Option<Version>,
) -> Result<Preview, ManagerError> {
    let version = version.unwrap_or_default();
    let store = app.state::<Arc<SettingsStore>>();
    let _operation = store.reserve()?;
    let (ticket, target) = {
        let plans = app.state::<Plans>();
        let plans = plans.0.lock().map_err(|_| Code::Io)?;
        let target = plans.provider_target(&store)?;
        (plans.serial, target)
    };
    let path = target.path.clone();
    let settings = store.get()?;
    let paths = store.core_paths()?;
    let before = services::json(&paths, "/api/v3/snapshot").await?;
    if before["settings"]["config_path"].as_str() != paths.config.to_str() {
        return Err(Code::ConfigInvalid.into());
    }
    let fragment = app
        .state::<Arc<CoreManager>>()
        .integrate_reserved(&store, version)?;
    let (value, _) = strict(fragment.as_bytes())?;
    let key = version.providers();
    let provider = value[key][ROUTER_PROVIDER].clone();
    let addr = before["settings"]["data_addr"]
        .as_str()
        .ok_or(Code::ConfigInvalid)?;
    if provider[version.options()]["baseURL"].as_str() != Some(&format!("http://{addr}/v1"))
        || provider[version.options()]["apiKey"].as_str()
            != Some(&format!("{{file:{}/data-token}}", paths.state.display()))
    {
        return Err(Code::ConfigInvalid.into());
    }
    let marker = if version == Version::V1 {
        &provider["options"]["headers"]
    } else {
        &provider["headers"]
    };
    if marker.as_object().is_none_or(|m| {
        m.len() != 1 || m.get("X-ModelRouter-Client").and_then(Value::as_str) != Some("opencode")
    }) {
        return Err(Code::ConfigInvalid.into());
    }
    // The candidate fragment and the live snapshot share one published view.
    // Verify the same fragment before and after the await so a changed
    // capability or limit cannot ride on an unchanged generation.
    editor::check_capabilities(&provider, version, &before)?;
    editor::check_limits(&provider, &before)?;
    let directory = Directory::open(path.parent().ok_or(Code::ConfigInvalid)?)?;
    let format = config_format(&path)?;
    let old = directory.read(json_name(&path)?)?;
    app.state::<Plans>()
        .0
        .lock()
        .map_err(|_| Code::Io)?
        .observe_selected_file(old.is_some())?;
    let current = match &old {
        Some((raw, _)) => document::parse(raw, format)?.value,
        None => serde_json::json!({}),
    };
    let ownership =
        editor::new_entry_ownership(&store, &path, &directory.identity()?, &current, version)?;
    let sibling = editor::sibling_guard(&target)?;
    let (next, fields, lines) =
        provider_preview(old.as_ref(), &provider, version, key, format, ownership)?;
    let after = services::json(&paths, "/api/v3/snapshot").await?;
    if generation(&before) != generation(&after) {
        return Err(Code::CoreRunning.into());
    }
    editor::check_capabilities(&provider, version, &after)?;
    editor::check_limits(&provider, &after)?;
    let plans = app.state::<Plans>();
    let mut plans = plans.0.lock().map_err(|_| Code::Io)?;
    if plans.serial != ticket {
        return Err(Code::ConfigInvalid.into());
    }
    plans.serial = plans.serial.checked_add(1).ok_or(Code::Io)?;
    let id = plans.serial;
    plans.prepared = Some(Prepared {
        path: path.clone(),
        target,
        directory,
        old,
        next,
        fields,
        version,
        ownership,
        candidate: provider,
        settings,
        paths,
        generation: generation(&after),
        sibling,
    });
    Ok(Preview { id, path, lines })
}

pub(super) fn json_name(path: &Path) -> Result<&str, Code> {
    if !path.is_absolute()
        || path
            .to_str()
            .is_none_or(|p| p.len() > 4096 || p.contains('\0'))
        || path
            .components()
            .any(|c| matches!(c, std::path::Component::ParentDir))
        || !path
            .extension()
            .and_then(|s| s.to_str())
            .is_some_and(|s| s.eq_ignore_ascii_case("json") || s.eq_ignore_ascii_case("jsonc"))
    {
        return Err(Code::ConfigInvalid);
    }
    path.file_name()
        .and_then(|s| s.to_str())
        .ok_or(Code::ConfigInvalid)
}
pub(super) fn format_for_name(name: &str) -> document::Format {
    if Path::new(name)
        .extension()
        .and_then(|s| s.to_str())
        .is_some_and(|s| s.eq_ignore_ascii_case("jsonc"))
    {
        document::Format::Jsonc
    } else {
        document::Format::Json
    }
}
pub(super) fn config_format(path: &Path) -> Result<document::Format, Code> {
    Ok(format_for_name(json_name(path)?))
}
fn write(store: &SettingsStore, prepared: &Prepared) -> Result<String, Code> {
    editor::publish_provider(
        store,
        editor::ProviderPlan {
            target: prepared.target.clone(),
            original: prepared.old.clone(),
            directory: prepared.directory.identity()?,
            missing_parent: !prepared.directory.missing.is_empty(),
            next: prepared.next.clone(),
            fields: prepared.fields.clone(),
            provider: prepared.candidate.clone(),
            version: prepared.version,
            ownership: prepared.ownership,
            sibling: prepared.sibling.clone(),
        },
    )
}
pub(super) fn publish(
    dir: &Directory,
    temp: &str,
    name: &str,
    exclusive: bool,
) -> Result<(), Code> {
    dir.validate()?;
    let temp = cname(temp.as_ref())?;
    let target = cname(name.as_ref())?;
    // Existing files: approved final check + atomic replace, not an external-editor CAS.
    let result = unsafe {
        if exclusive {
            libc::linkat(
                dir.file.as_raw_fd(),
                temp.as_ptr(),
                dir.file.as_raw_fd(),
                target.as_ptr(),
                0,
            )
        } else {
            libc::renameat(
                dir.file.as_raw_fd(),
                temp.as_ptr(),
                dir.file.as_raw_fd(),
                target.as_ptr(),
            )
        }
    };
    if result == 0 {
        Ok(())
    } else {
        Err(Code::Io)
    }
}
pub(super) fn verify_backup(dir: &Directory, name: &str, raw: &[u8]) -> Result<(), Code> {
    if !dir
        .read(name)?
        .is_some_and(|(bytes, stamp)| bytes == raw && stamp.mode & 0o7777 == 0o600)
    {
        return Err(Code::Io);
    }
    Ok(())
}
#[tauri::command]
pub async fn opencode_write(app: tauri::AppHandle, id: u64) -> Result<(), Code> {
    let prepared = {
        let plans = app.state::<Plans>();
        let mut plans = plans.0.lock().map_err(|_| Code::Io)?;
        if plans.serial != id {
            return Err(Code::ConfigInvalid);
        }
        plans.prepared.take().ok_or(Code::ConfigInvalid)?
    };
    let store = app.state::<Arc<SettingsStore>>();
    commit_prepared(&store, &prepared, &app.state::<Plans>()).await
}
async fn commit_prepared(
    store: &SettingsStore,
    prepared: &Prepared,
    plans: &Plans,
) -> Result<(), Code> {
    let _operation = store.reserve()?;
    if store.get()? != prepared.settings
        || store.core_paths()? != prepared.paths
        || plans
            .0
            .lock()
            .map_err(|_| Code::Io)?
            .provider_target(store)?
            .path
            != prepared.path
    {
        return Err(Code::ConfigInvalid);
    }
    let s = services::json(&store.core_paths()?, "/api/v3/snapshot").await?;
    if generation(&s) != prepared.generation {
        return Err(Code::CoreRunning);
    }
    // The same candidate fragment approved by preview is checked again against
    // the post-await live view before anything is written.
    editor::check_capabilities(&prepared.candidate, prepared.version, &s)?;
    editor::check_limits(&prepared.candidate, &s)?;
    let mut plans = plans.0.lock().map_err(|_| Code::Io)?;
    plans.observe_selected_file(prepared.old.is_some())?;
    plans
        .publish_selected(|| write(store, prepared))
        .map(|_| ())
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::settings::CoreOwnership;
    use serde_json::json;
    use std::io::Write;

    struct Idle;
    impl CoreOwnership for Idle {
        fn with_running(
            &self,
            update: &mut dyn FnMut(bool) -> Result<(), crate::manager::ManagerError>,
        ) -> Result<(), crate::manager::ManagerError> {
            update(false)
        }
    }

    fn settings_store() -> (tempfile::TempDir, SettingsStore) {
        let root = tempfile::tempdir().unwrap();
        let home = root.path().join("home");
        let config = root.path().join("config");
        for dir in [&home, &config] {
            fs::create_dir_all(dir).unwrap();
        }
        (root, SettingsStore::new(home, config, Arc::new(Idle)))
    }

    fn generated(version: Version) -> Value {
        match version {
            Version::V1 => serde_json::json!({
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
            }),
            Version::V2 => serde_json::json!({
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
            }),
        }
    }

    #[test]
    fn startup_default_fallback_is_display_only_but_explicit_default_authorizes_reads() {
        let (root, store) = settings_store();
        let default = default_target_path(&store).unwrap();
        assert_eq!(
            default.file_name().and_then(|name| name.to_str()),
            Some("opencode.json")
        );

        let mut plans = PlanState::default();
        assert!(!plans.read_allowed());
        let startup = plans.target_for_editor(&store).unwrap();
        assert!(startup.is_default);
        assert_eq!(startup.path, default);
        assert_eq!(startup.generation, "1");

        let custom = root.path().join("custom.jsonc");
        assert_eq!(preset_target(TargetAction::Open, &store), Ok(None));
        assert_eq!(preset_target(TargetAction::Choose, &store), Ok(None));
        plans.select(Some(custom), true, false).unwrap();
        assert!(plans.read_allowed());
        assert!(!plans.target_for_editor(&store).unwrap().is_default);
        let previous = plans.generation;

        assert_eq!(
            preset_target(TargetAction::Default, &store),
            Ok(Some(default.clone()))
        );
        plans
            .select(
                preset_target(TargetAction::Default, &store).unwrap(),
                true,
                false,
            )
            .unwrap();
        let explicit = plans.target_for_editor(&store).unwrap();
        assert!(plans.read_allowed());
        assert!(explicit.is_default);
        assert_eq!(explicit.path, default);
        assert!(plans.generation > previous);
        assert!(plans.prepared.is_none());
    }

    #[test]
    fn persisted_choice_is_restored_and_missing_files_stay_explicit() {
        let (root, store) = settings_store();
        let chosen = root.path().join("chosen.jsonc");
        fs::write(&chosen, b"{}").unwrap();
        store.set_opencode_target_path(&chosen).unwrap();

        let mut plans = PlanState::default();
        let target = plans.target_for_editor(&store).unwrap();
        assert!(plans.read_allowed());
        assert!(target.chosen);
        assert!(!target.missing);
        assert!(!target.is_default);
        assert_eq!(target.path, chosen);

        fs::remove_file(&chosen).unwrap();
        let mut reopened = PlanState::default();
        let missing = reopened.target_for_editor(&store).unwrap();
        assert!(reopened.read_allowed());
        assert!(missing.chosen);
        assert!(missing.missing);
        assert_eq!(missing.path, chosen);

        let default = default_target_path(&store).unwrap();
        fs::create_dir_all(default.parent().unwrap()).unwrap();
        fs::write(&default, b"{}").unwrap();
        store.set_opencode_target_path(&default).unwrap();
        let mut explicit_default = PlanState::default();
        let target = explicit_default.target_for_editor(&store).unwrap();
        assert!(target.chosen);
        assert!(target.is_default);
        assert!(!target.missing);

        // An explicit in-session choice is what authorizes the provider-only and
        // managed flows; a restored one is not.
        let picked = root.path().join("picked.jsonc");
        fs::write(&picked, b"{}").unwrap();
        let mut provider_plans = PlanState::default();
        assert!(!provider_plans.session_read_allowed());
        provider_plans
            .select(Some(picked.clone()), true, false)
            .unwrap();
        assert!(provider_plans.session_read_allowed());
        assert_eq!(
            provider_plans.target_for_display(&store).unwrap().path,
            picked
        );
        let mut restored_only = PlanState::default();
        restored_only.target_for_editor(&store).unwrap();
        assert!(!restored_only.session_read_allowed());
        assert!(matches!(
            restored_only.provider_target(&store),
            Err(Code::OpencodeSelectionRequired)
        ));
        let display = restored_only.target_for_display(&store).unwrap();
        assert_eq!(display.path, default_target_path(&store).unwrap());
        assert!(!display.chosen);
    }

    #[test]
    fn authorized_check_reads_only_the_chosen_file_and_unselected_never_reads() {
        let dir = tempfile::tempdir().unwrap();
        let chosen = dir.path().join("opencode.json");
        fs::write(&chosen, br#"{"theme":"dark"}"#).unwrap();
        // A malformed sibling must not be parsed when the chosen file is the
        // only authorized path.
        fs::write(dir.path().join("opencode.jsonc"), b"{ broken").unwrap();
        let target = Target {
            path: chosen.clone(),
            is_default: true,
            chosen: true,
            missing: false,
            generation: "1".into(),
        };
        let check = inspect_authorized(
            &target,
            None,
            Path::new("/fixture/state"),
            None,
            Version::V2,
        )
        .unwrap();
        assert_ne!(check.state, "error");
        assert!(!check.shadow);

        // Without a choice the display-only check never opens any file. The
        // chosen path is a directory here, so a real read would fail.
        std::fs::remove_file(&chosen).unwrap();
        fs::create_dir(&chosen).unwrap();
        let display = Target {
            path: chosen,
            is_default: true,
            chosen: false,
            missing: false,
            generation: "1".into(),
        };
        let check = unselected_check(display.clone());
        assert_eq!(check.state, "absent");
        assert_eq!(check.target.path, display.path);
        assert!(!check.target.chosen);
        assert!(check.evidence.is_none());
        assert_eq!(check.reason, "尚未选择配置文件；不会读取默认文件");
    }

    #[test]
    fn vanished_selected_file_is_not_recreated_but_explicit_new_path_may_be() {
        let (root, store) = settings_store();
        let existing = root.path().join("existing.jsonc");
        fs::write(&existing, b"{}").unwrap();
        let mut plans = PlanState::default();
        plans.select(Some(existing.clone()), true, false).unwrap();
        fs::remove_file(&existing).unwrap();
        assert_eq!(
            plans.observe_selected_file(read(&existing).unwrap().is_some()),
            Err(Code::OpencodeTargetMissing)
        );

        let new_path = root.path().join("new-location.jsonc");
        let mut explicit_new = PlanState::default();
        explicit_new
            .select(Some(new_path.clone()), true, true)
            .unwrap();
        let p = prepared(new_path.clone());
        assert!(p.old.is_none());
        explicit_new.observe_selected_file(p.old.is_some()).unwrap();
        explicit_new.publish_selected(|| write(&store, &p)).unwrap();
        fs::remove_file(&new_path).unwrap();
        assert_eq!(
            explicit_new.observe_selected_file(read(&new_path).unwrap().is_some()),
            Err(Code::OpencodeTargetMissing)
        );
    }

    #[test]
    fn v2_checker_reads_native_settings_agents_and_variant_references() {
        for package in [
            "@opencode/ai/providers/openai-compatible",
            "@opencode/ai/providers/openai-compatible/responses",
        ] {
            let dir = tempfile::tempdir().unwrap();
            let mut provider = generated(Version::V2);
            provider["package"] = json!(package);
            let tree = json!({"providers": {"sluice": provider}, "agents": {"coder": {"model": "local-router/build#high"}}});
            fs::write(dir.path().join("opencode.json"), tree.to_string()).unwrap();
            let c = inspect_dir(
                dir.path(),
                Some("127.0.0.1:19002"),
                Path::new("/fixture/state"),
                &["build".into()],
                Version::V2,
            );
            assert_eq!(c.state, "good");
            assert!(c.details.iter().any(|d| d == "agent coder → build"));
        }
    }
    #[test]
    fn check_ignores_snapshot_endpoints_outside_the_filtered_fragment_models() {
        let dir = tempfile::tempdir().unwrap();
        let provider = generated(Version::V2);
        let tree = json!({"providers": {ROUTER_PROVIDER: provider}});
        fs::write(dir.path().join("opencode.json"), tree.to_string()).unwrap();
        let mut snapshot = legacy_check_snapshot(&["build".into()]);
        snapshot["endpoints"].as_array_mut().unwrap().push(json!({
            "id": "decide",
            "context_limit": 1000,
            "output_limit": 100
        }));
        let c = inspect_sources(
            dir.path(),
            None,
            Some(CheckCore {
                addr: "127.0.0.1:19002",
                routes: check_routes(&["build".into()]),
                snapshot: Some(&snapshot),
            }),
            Path::new("/fixture/state"),
            None,
            Version::V2,
            "1",
        );
        assert_eq!(c.state, "good", "{:?}", c.details);
        assert!(c.evidence.unwrap().configuration_matches);
    }

    #[test]
    fn check_refuses_input_only_limit_drift() {
        let routes = ["build".into()];
        let legacy = legacy_check_snapshot(&routes);
        let mut with_input = legacy.clone();
        with_input["endpoints"][0]["open_code_limit"] =
            json!({"context": 200000, "input": 150000, "output": 100000});
        // The nested declaration takes precedence over wider legacy fields.
        with_input["endpoints"][0]["context_limit"] = json!(210000);
        let mut without_input = with_input.clone();
        without_input["endpoints"][0]["open_code_limit"] =
            json!({"context": 200000, "output": 100000});
        for version in [Version::V1, Version::V2] {
            let dir = tempfile::tempdir().unwrap();
            for (snapshot, input, matches) in [
                (Some(&with_input), Some(150000), true),
                (Some(&with_input), Some(149999), false),
                (Some(&with_input), None, false),
                (Some(&without_input), Some(150000), false),
                (Some(&without_input), None, true),
                (Some(&legacy), Some(150000), false),
                (Some(&legacy), None, true),
                (None, Some(150000), false),
            ] {
                let mut provider = generated(version);
                if let Some(input) = input {
                    provider["models"]["build"]["limit"]["input"] = json!(input);
                }
                let tree = json!({(version.providers()): {ROUTER_PROVIDER: provider}});
                fs::write(dir.path().join("opencode.json"), tree.to_string()).unwrap();
                let c = inspect_sources(
                    dir.path(),
                    None,
                    Some(CheckCore {
                        addr: "127.0.0.1:19002",
                        routes: check_routes(&routes),
                        snapshot,
                    }),
                    Path::new("/fixture/state"),
                    None,
                    version,
                    "1",
                );
                assert_eq!(
                    c.evidence.unwrap().configuration_matches,
                    matches,
                    "file input {input:?}, live snapshot {snapshot:?}"
                );
                assert_eq!(c.state, if matches { "good" } else { "caution" });
            }
        }
    }
    #[test]
    fn v2_sync_keeps_an_explicit_chat_runtime() {
        let raw = br#"{ "providers": { "sluice": { "package": "@opencode/ai/providers/openai-compatible", "settings": {"baseURL":"http://127.0.0.1:1/v1","apiKey":"old"}, "models": {"old": {}} } } }"#;
        let result = patch(
            raw,
            &generated(Version::V2),
            Version::V2,
            document::Format::Json,
        )
        .unwrap();
        let parsed: Value = serde_json::from_slice(&result).unwrap();
        assert_eq!(
            parsed["providers"]["sluice"]["package"],
            "@opencode/ai/providers/openai-compatible"
        );
        assert_eq!(
            parsed["providers"]["sluice"]["settings"]["baseURL"],
            "http://127.0.0.1:19002/v1"
        );
        assert!(parsed["providers"]["sluice"]["settings"]
            .get("include")
            .is_none());
        assert!(parsed["providers"]["sluice"].get("compatibility").is_none());
        assert!(parsed["providers"]["sluice"]["models"]["build"].is_object());
    }
    // The preview lines must describe exactly the leaves the writer will change,
    // with no raw config or private values, for a file that keeps an explicit
    // Chat runtime, an explicit include, and an unrelated compatibility member.
    #[test]
    fn v2_preview_matches_the_approved_write_and_leaks_no_private_values() {
        let raw = br#"{
  "providers": {
    "local-router": {
      "package": "@opencode/ai/providers/openai-compatible",
      "settings": {"baseURL": "http://127.0.0.1:1/v1", "apiKey": "{env:PRIVATE_SENTINEL}", "include": ["reasoning.encrypted_content"]},
      "compatibility": {"requireFinishReason": false},
      "headers": {"X-ModelRouter-Client": "opencode"},
      "models": {"old": {"name": "PRIVATE_SENTINEL"}}
    },
    "other": {"apiKey": "{file:/private/SECRET}"}
  }
}"#;
        let format = document::Format::Json;
        let old = Some((
            raw.to_vec(),
            Stamp {
                dev: 0,
                ino: 0,
                mode: 0,
                modified: UNIX_EPOCH,
            },
        ));
        let (next, _, lines) = provider_preview(
            old.as_ref(),
            &generated(Version::V2),
            Version::V2,
            "providers",
            format,
            editor::EntryOwnership::Proven,
        )
        .unwrap();
        assert_eq!(
            next,
            patch(raw, &generated(Version::V2), Version::V2, format).unwrap()
        );
        let text = lines.join("\n");
        for private in [
            "PRIVATE_SENTINEL",
            "{file:/private",
            "{env:",
            "reasoning.encrypted_content",
            "PRIVATE",
        ] {
            assert!(!text.contains(private), "preview leaked {private}: {text}");
        }
        // Preserved members are not presented as changes.
        assert!(
            !text.contains("local-router 包"),
            "preserved Chat package shown as changed: {text}"
        );
        assert!(
            !text.contains("响应 include"),
            "preserved include shown as changed: {text}"
        );
        assert!(
            !text.contains("requireFinishReason") && !text.contains("supportsPromptCacheKey"),
            "preserved compatibility shown as changed: {text}"
        );
        // Actual changes remain visible without printing values.
        assert!(text.contains("sluice 接入地址"));
        assert!(text.contains("sluice 令牌引用（值不显示）"));
        let parsed: Value = serde_json::from_slice(&next).unwrap();
        assert_eq!(
            parsed["providers"]["sluice"]["package"],
            "@opencode/ai/providers/openai-compatible/responses"
        );
        // No cache workaround is written; the pre-rename entry keeps its own
        // explicit include and compatibility bytes.
        assert!(parsed["providers"]["sluice"]["settings"]
            .get("include")
            .is_none());
        assert!(parsed["providers"]["sluice"].get("compatibility").is_none());
        // The pre-rename entry is kept byte-intact, including its explicit
        // include and compatibility member.
        assert_eq!(
            parsed["providers"]["local-router"]["package"],
            "@opencode/ai/providers/openai-compatible"
        );
        assert_eq!(
            parsed["providers"]["local-router"]["settings"]["include"],
            serde_json::json!(["reasoning.encrypted_content"])
        );
        assert_eq!(
            parsed["providers"]["local-router"]["compatibility"]["requireFinishReason"],
            serde_json::json!(false)
        );
    }

    #[test]
    fn v2_patch_preserves_v1_and_unrelated_bytes() {
        let raw = br#"{ "provider": {"unrelated":{"old":true}}, "providers": { "other": {"secret":"SENTINEL"}, "sluice": {"stale":true, "models":{"build":{"variants":{"high":{}}}}} }, "agents": {"coder":{"model":"sluice/build#high"}} }"#;
        let result = patch(
            raw,
            &generated(Version::V2),
            Version::V2,
            document::Format::Json,
        )
        .unwrap();
        let text = String::from_utf8(result.clone()).unwrap();
        assert!(text.contains(r#""provider": {"unrelated":{"old":true}}"#));
        assert!(text.contains(r#""other": {"secret":"SENTINEL"}"#));
        assert!(text.contains(r#""stale":true"#));
        assert!(text.contains(r#""agents": {"coder":{"model":"sluice/build#high"}}"#));
        let parsed: Value = serde_json::from_slice(&result).unwrap();
        assert_eq!(
            parsed["providers"]["sluice"]["package"],
            "@opencode/ai/providers/openai-compatible/responses"
        );
        assert_eq!(
            parsed["providers"]["sluice"]["settings"]["baseURL"],
            "http://127.0.0.1:19002/v1"
        );
        assert_eq!(
            parsed["providers"]["sluice"]["headers"]["X-ModelRouter-Client"],
            "opencode"
        );
        assert_eq!(
            parsed["providers"]["sluice"]["models"]["build"]["limit"]["context"],
            200000
        );
        assert_eq!(parsed["providers"]["sluice"]["stale"], true);
        assert_eq!(parsed["provider"]["unrelated"]["old"], true);
    }
    #[test]
    fn v2_normalizes_each_source_before_layering_and_does_not_inherit_legacy_entry() {
        let dir = tempfile::tempdir().unwrap();
        fs::write(dir.path().join("opencode.json"), br#"{"provider":{"sluice":{"options":{"baseURL":"http://127.0.0.1:19001/v1","apiKey":"{file:/fixture/state/data-token}"},"models":{"old":{}}}},"providers":{"sluice":{"settings":{"apiKey":"{file:/fixture/state/data-token}"},"models":{"build":{"limit":{"context":200000,"output":100000}}}}}}"#).unwrap();
        let inspect = || {
            inspect_dir(
                dir.path(),
                Some("127.0.0.1:19002"),
                Path::new("/fixture/state"),
                &["build".into()],
                Version::V2,
            )
        };
        let before = inspect();
        assert_eq!(before.state, "caution");
        assert_eq!(
            before.details,
            vec![
                "地址和当前 Core 不一致",
                "旧接入未带客户端标记；可重新预览接入以观察标记流量"
            ]
        );
        fs::write(
            dir.path().join("opencode.jsonc"),
            br#"{ // v1 syntax in a later source still overrides v2 settings
          "provider":{"sluice":{"options":{"baseURL":"http://127.0.0.1:19002/v1"}}},
        }"#,
        )
        .unwrap();
        let after = inspect();
        assert_eq!(after.state, "good");
        assert!(after.shadow);
    }
    #[test]
    fn v2_writer_creates_native_map_and_keeps_legacy_config_and_private_backup() {
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().canonicalize().unwrap().join("opencode.json");
        let old = br#"{ "provider":{"local-router":{"old":true}}, "agents":{"build":{"model":"other/model"}} }"#;
        fs::write(&path, old).unwrap();
        let provider = generated(Version::V2);
        let mut p = prepared(path.clone());
        p.next = patch(old, &provider, Version::V2, document::Format::Json).unwrap();
        write_test(&p).unwrap();
        let next: Value = serde_json::from_slice(&fs::read(&path).unwrap()).unwrap();
        assert_eq!(
            next["providers"]["sluice"]["package"],
            "@opencode/ai/providers/openai-compatible/responses"
        );
        assert_eq!(
            next["providers"]["sluice"]["models"]["build"]["name"],
            "build"
        );
        assert_eq!(next["provider"]["local-router"]["old"], true);
        assert_eq!(next["agents"]["build"]["model"], "other/model");
        let backup = fs::read_dir(dir.path())
            .unwrap()
            .map(|e| e.unwrap().path())
            .find(|p| p.extension().is_some_and(|x| x == "bak"))
            .unwrap();
        assert_eq!(fs::read(&backup).unwrap(), old);
        assert_eq!(fs::metadata(backup).unwrap().mode() & 0o777, 0o600);
        for raw in [
            r#"{"providers":false}"#,
            r#"{"providers":{},"providers":{}}"#,
        ] {
            assert!(patch(
                raw.as_bytes(),
                &provider,
                Version::V2,
                document::Format::Json
            )
            .is_err());
        }
    }
    #[test]
    fn backup_verification_refuses_public_permissions_even_when_bytes_match() {
        let root = tempfile::tempdir().unwrap();
        let dir = Directory::open(&root.path().canonicalize().unwrap()).unwrap();
        fs::write(dir.path.join("backup"), b"approved original").unwrap();
        fs::set_permissions(dir.path.join("backup"), fs::Permissions::from_mode(0o644)).unwrap();
        assert_eq!(
            verify_backup(&dir, "backup", b"approved original"),
            Err(Code::Io)
        );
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
    fn legacy_writer_rejects_inherited_acl_before_sensitive_backup_or_temp_bytes() {
        let root = tempfile::tempdir().unwrap();
        let dir = root.path().canonicalize().unwrap();
        let path = dir.join("opencode.json");
        let original = br#"{"provider":{"local-router":{"options":{"apiKey":"SECRET_SENTINEL"},"models":{"build":{"name":"SECRET_SENTINEL"}}}}}"#;
        fs::write(&path, original).unwrap();
        let prepared = prepared(path.clone());
        add_inheritable_acl(&dir);
        let probe = dir.join("acl-probe");
        fs::write(&probe, b"probe").unwrap();
        assert_eq!(
            reject_acl(&File::open(&probe).unwrap()),
            Err(Code::OpencodeUnsupported)
        );
        fs::remove_file(&probe).unwrap();
        assert_eq!(write_test(&prepared), Err(Code::OpencodeUnsupported));
        assert_eq!(fs::read(&path).unwrap(), original);
        assert_eq!(fs::read_dir(&dir).unwrap().count(), 1);
    }
    #[test]
    fn jsonc_merges_nested_keys_after_json_without_resolving_file_references() {
        let dir = tempfile::tempdir().unwrap();
        std::fs::write(dir.path().join("opencode.json"),r#"{"provider":{"sluice":{"options":{"baseURL":"http://127.0.0.1:19001/v1","apiKey":"{file:/fixture/state/data-token}"},"models":{"build":{"limit":{"context":200000,"output":100000}}}}},"agent":{"coder":{"model":"local-router/build"}}}"#).unwrap();
        std::fs::write(dir.path().join("opencode.jsonc"),"{ // override only this nested key\n\"provider\":{\"sluice\":{\"options\":{\"baseURL\":\"http://127.0.0.1:19002/v1\",},},},}").unwrap();
        let c = inspect_dir(
            dir.path(),
            Some("127.0.0.1:19002"),
            Path::new("/fixture/state"),
            &["build".into()],
            Version::V1,
        );
        assert_eq!(c.state, "good");
        assert!(c.shadow);
        assert!(c.details.iter().any(|d| d.contains("coder")));
        let c = inspect_dir(
            dir.path(),
            Some("127.0.0.1:19002"),
            Path::new("/fixture/state"),
            &["plan".into()],
            Version::V1,
        );
        assert_eq!(c.state, "caution");
        assert!(c.reason.contains("plan"));
    }
    #[test]
    fn checker_parse_errors_are_generic_and_never_echo_content() {
        let dir = tempfile::tempdir().unwrap();
        std::fs::write(
            dir.path().join("opencode.json"),
            "{\"PRIVATE_TOKEN_SENTINEL\":",
        )
        .unwrap();
        let c = inspect_dir(
            dir.path(),
            Some("127.0.0.1:19001"),
            Path::new("/fixture/state"),
            &[],
            Version::V1,
        );
        assert_eq!(c.state, "error");
        assert_eq!(c.reason, "读不懂这个文件");
        assert!(!format!("{c:?}").contains("PRIVATE_TOKEN"));
    }
    #[test]
    fn patch_preserves_every_unrelated_byte_and_rejects_ambiguous_input() {
        let raw=b"{\n \"agent\" : {\"build\": {\"model\":\"other/name\"}},\n \"provider\": {\"other\": {\"key\":\"do-not-touch\"}, \"sluice\" : {\"old\":true, \"options\": {\"headers\": {\"X-Custom\": \"KEEP\"}}}},\n \"opaque\": [1e3, \"text\"]\n}\n";
        let result = patch(
            raw,
            &generated(Version::V1),
            Version::V1,
            document::Format::Json,
        )
        .unwrap();
        let text = String::from_utf8(result.clone()).unwrap();
        assert!(text.contains(r#""agent" : {"build": {"model":"other/name"}}"#));
        assert!(text.contains(r#""other": {"key":"do-not-touch"}"#));
        assert!(text.contains(r#""X-Custom": "KEEP""#));
        assert!(text.contains(r#""opaque": [1e3, "text"]"#));
        let parsed: Value = serde_json::from_slice(&result).unwrap();
        assert_eq!(
            parsed["provider"]["sluice"]["npm"],
            "@ai-sdk/openai-compatible"
        );
        assert_eq!(
            parsed["provider"]["sluice"]["options"]["baseURL"],
            "http://127.0.0.1:19002/v1"
        );
        assert_eq!(
            parsed["provider"]["sluice"]["models"]["build"]["limit"]["output"],
            100000
        );
        assert_eq!(parsed["provider"]["sluice"]["old"], true);
        for raw in [
            r#"{"provider":{},"provider":{}}"#,
            r#"{"x":1,}"#,
            "{/* comment */}",
            r#"{"provider":false}"#,
            r#"{"provider":{"sluice":false}}"#,
            r#"{"provider":{"sluice":{"options":false}}}"#,
            r#"{"provider":{"sluice":{"models":false}}}"#,
            r#"{"provider":{"sluice":{"options":{"baseURL":1}}}}"#,
            r#"{"provider":{"sluice":{"options":{"headers":{"X-ModelRouter-Client":"opencode","x-modelrouter-client":"opencode"}}}}}"#,
        ] {
            assert!(patch(
                raw.as_bytes(),
                &generated(Version::V1),
                Version::V1,
                document::Format::Json
            )
            .is_err());
        }
        for raw in [
            "{}",
            r#"{"agent":{"build":{"model":"x/y"}}}"#,
            r#"{"provider":{}}"#,
        ] {
            let p = patch(
                raw.as_bytes(),
                &generated(Version::V1),
                Version::V1,
                document::Format::Json,
            )
            .unwrap();
            let v: Value = serde_json::from_slice(&p).unwrap();
            assert_eq!(v["provider"]["sluice"]["npm"], "@ai-sdk/openai-compatible");
            assert_eq!(v["provider"]["sluice"]["models"]["build"]["name"], "build");
            assert!(v["provider"].get("model-router").is_none());
        }
    }
    fn prepared(path: PathBuf) -> Prepared {
        prepared_with_ownership(path, editor::EntryOwnership::Absent)
    }
    fn prepared_with_ownership(path: PathBuf, ownership: editor::EntryOwnership) -> Prepared {
        let old = read(&path).unwrap();
        let provider = generated(Version::V1);
        let format = config_format(&path).unwrap_or(document::Format::Json);
        let (next, fields, _) = provider_preview(
            old.as_ref(),
            &provider,
            Version::V1,
            Version::V1.providers(),
            format,
            ownership,
        )
        .unwrap();
        let settings = Settings {
            router_source: crate::settings::RouterSource::Custom,
            router_path: String::new(),
            config_path: None,
            state_dir: None,
            auto_start_core: false,
        };
        let paths = crate::paths::resolve(path.parent().unwrap(), &settings).unwrap();
        Prepared {
            directory: Directory::open(path.parent().unwrap()).unwrap(),
            target: Target {
                path: path.clone(),
                is_default: false,
                chosen: true,
                missing: false,
                generation: "1".into(),
            },
            path,
            old,
            next,
            fields,
            version: Version::V1,
            ownership: editor::EntryOwnership::Absent,
            candidate: provider,
            settings,
            paths,
            generation: Value::Null,
            sibling: None,
        }
    }
    // Direct provider writes in tests use a private journal root; ownership
    // tests that need the same record across calls use write(&store, ...).
    fn write_test(prepared: &Prepared) -> Result<(), Code> {
        let (_root, store) = settings_store();
        write(&store, prepared).map(|_| ())
    }
    // Mirrors the production preview steps (ownership record and default
    // sibling guard) so tests can exercise durable ownership across calls.
    fn prepared_at(store: &SettingsStore, path: &Path) -> Prepared {
        let old = read(path).unwrap();
        let provider = generated(Version::V1);
        let format = config_format(path).unwrap_or(document::Format::Json);
        let directory = Directory::open(path.parent().unwrap()).unwrap();
        let current = match &old {
            Some((raw, _)) => document::parse(raw, format).unwrap().value,
            None => json!({}),
        };
        let ownership = editor::new_entry_ownership(
            store,
            path,
            &directory.identity().unwrap(),
            &current,
            Version::V1,
        )
        .unwrap();
        let target = Target {
            path: path.to_path_buf(),
            is_default: true,
            chosen: true,
            missing: false,
            generation: "1".into(),
        };
        let sibling = editor::sibling_guard(&target).unwrap();
        let (next, fields, _) = provider_preview(
            old.as_ref(),
            &provider,
            Version::V1,
            Version::V1.providers(),
            format,
            ownership,
        )
        .unwrap();
        let settings = Settings {
            router_source: crate::settings::RouterSource::Custom,
            router_path: String::new(),
            config_path: None,
            state_dir: None,
            auto_start_core: false,
        };
        let paths = crate::paths::resolve(path.parent().unwrap(), &settings).unwrap();
        Prepared {
            directory,
            target,
            path: path.to_path_buf(),
            old,
            next,
            fields,
            version: Version::V1,
            ownership,
            candidate: provider,
            settings,
            paths,
            generation: Value::Null,
            sibling,
        }
    }
    #[test]
    fn choosing_another_json_invalidates_the_previous_preview() {
        let root = tempfile::tempdir().unwrap();
        let dir = root.path().canonicalize().unwrap();
        let mut plans = PlanState {
            serial: 7,
            generation: 4,
            prepared: Some(prepared(dir.join("opencode.json"))),
            selected: None,
            chosen: false,
            missing: false,
            session_chosen: true,
            creation_allowed: false,
            editor_restored: true,
            editor: Default::default(),
        };
        plans
            .select(Some(dir.join("extra.json")), true, false)
            .unwrap();
        assert!(plans.prepared.is_none());
        assert_ne!(plans.serial, 7);
        assert_eq!(plans.generation, 5);
        assert_eq!(fs::read_dir(dir).unwrap().count(), 0);
    }
    #[test]
    fn changing_the_selected_file_accepts_jsonc_but_never_approves_another_destination() {
        let root = tempfile::tempdir().unwrap();
        let dir = root.path().canonicalize().unwrap();
        let mut plans = PlanState {
            serial: 7,
            generation: 4,
            prepared: Some(prepared(dir.join("opencode.json"))),
            selected: None,
            chosen: false,
            missing: false,
            session_chosen: true,
            creation_allowed: false,
            editor_restored: true,
            editor: Default::default(),
        };
        let jsonc = dir.join("extra.JSONC");
        plans.select(Some(jsonc.clone()), true, false).unwrap();
        assert!(plans.prepared.is_none());
        assert_eq!(plans.serial, 8);
        assert_eq!(plans.generation, 5);
        assert_eq!(plans.selected, Some(jsonc));

        plans.prepared = Some(prepared(dir.join("later.json")));
        let selected = plans.selected.clone();
        for name in ["extra.txt", "extra.json.bak"] {
            assert_eq!(
                plans.select(Some(dir.join(name)), true, false),
                Err(Code::ConfigInvalid)
            );
            assert_eq!(plans.serial, 8);
            assert_eq!(plans.generation, 5);
            assert_eq!(plans.selected, selected);
            assert!(plans.prepared.is_some());
        }
    }
    #[test]
    fn target_extensions_and_no_fallback() {
        for name in ["opencode.JSON", "opencode.JSONC", "opencode.Jsonc"] {
            let path = PathBuf::from(format!("/fixture/{name}"));
            assert_eq!(json_name(&path), Ok(name));
            assert_eq!(
                config_format(&path),
                Ok(if name.to_ascii_lowercase().ends_with(".jsonc") {
                    document::Format::Jsonc
                } else {
                    document::Format::Json
                })
            );
        }
        for path in [
            "relative/opencode.json",
            "/fixture/../opencode.json",
            "/fixture/opencode.json.bak",
            "/fixture/opencode.jsonc.txt",
            "/fixture/opencode",
        ] {
            assert_eq!(json_name(Path::new(path)), Err(Code::ConfigInvalid));
        }
        let long = format!("/fixture/{}.json", "a".repeat(4096));
        assert_eq!(json_name(Path::new(&long)), Err(Code::ConfigInvalid));
        assert_eq!(
            json_name(Path::new("/fixture/opencode\0.json")),
            Err(Code::ConfigInvalid)
        );

        let mut plans = PlanState::default();
        assert_eq!(plans.generation, 1);
        plans
            .select(Some(PathBuf::from("/fixture/extra.JSONC")), true, false)
            .unwrap();
        assert_eq!(plans.generation, 2);
        let selected = plans.selected.clone();
        for bad in [
            "/fixture/extra.txt",
            "/fixture/../extra.json",
            "/fixture/extra.json.bak",
        ] {
            assert_eq!(
                plans.select(Some(PathBuf::from(bad)), true, false),
                Err(Code::ConfigInvalid)
            );
            assert_eq!(plans.generation, 2);
            assert_eq!(plans.selected, selected);
        }
        plans.select(None, false, false).unwrap();
        assert_eq!(plans.generation, 3);
        assert_eq!(plans.selected, None);

        let encoded = serde_json::to_value(Target {
            path: PathBuf::from("/fixture/extra.JSONC"),
            is_default: false,
            chosen: true,
            missing: false,
            generation: "3".into(),
        })
        .unwrap();
        assert_eq!(encoded["generation"], "3");
        assert_eq!(encoded["path"], "/fixture/extra.JSONC");
    }
    #[test]
    fn target_action_wire_round_trip_and_unknown_rejection() {
        assert!(matches!(
            serde_json::from_str::<TargetAction>("\"open\"").unwrap(),
            TargetAction::Open
        ));
        assert!(matches!(
            serde_json::from_str::<TargetAction>("\"choose\"").unwrap(),
            TargetAction::Choose
        ));
        assert!(matches!(
            serde_json::from_str::<TargetAction>("\"default\"").unwrap(),
            TargetAction::Default
        ));
        assert!(serde_json::from_str::<TargetAction>("\"delete\"").is_err());
        assert!(serde_json::from_str::<TargetAction>("\"Open\"").is_err());
    }
    #[test]
    fn extension_does_not_make_a_directory_or_special_file_readable_as_a_configuration() {
        let root = tempfile::tempdir().unwrap();
        let dir = root.path().canonicalize().unwrap();
        let folder = dir.join("folder.JSONC");
        fs::create_dir(&folder).unwrap();
        assert_eq!(read(&folder), Err(Code::ConfigUnreadable));
        let fifo = dir.join("pipe.json");
        let name = CString::new(fifo.to_str().unwrap()).unwrap();
        assert_eq!(unsafe { libc::mkfifo(name.as_ptr(), 0o600) }, 0);
        assert_eq!(read(&fifo), Err(Code::ConfigUnreadable));
    }
    #[test]
    fn custom_file_check_is_independent_of_global_overrides_and_never_claims_loaded() {
        let root = tempfile::tempdir().unwrap();
        let dir = root.path().canonicalize().unwrap();
        fs::write(dir.join("opencode.json"), b"invalid base configuration").unwrap();
        fs::write(dir.join("opencode.jsonc"), b"invalid global override").unwrap();
        fs::write(dir.join("extra.json"), br#"{"providers":{"sluice":{"settings":{"baseURL":"http://127.0.0.1:19001/v1","apiKey":"{file:/fixture/state/data-token}"},"models":{"build":{"limit":{"context":200000,"output":100000}}}}}}"#).unwrap();
        let routes = ["build".into()];
        let snapshot = legacy_check_snapshot(&routes);
        let core = || {
            Some(CheckCore {
                addr: "127.0.0.1:19001",
                routes: check_routes(&routes),
                snapshot: Some(&snapshot),
            })
        };
        let c = inspect_sources(
            &dir,
            Some("extra.json"),
            core(),
            Path::new("/fixture/state"),
            None,
            Version::V2,
            "1",
        );
        assert_eq!(c.state, "caution");
        assert!(c.reason.contains("匹配"));
        assert!(c.reason.contains("加载状态未确认"));
        assert_eq!(c.target.path, dir.join("extra.json"));
        assert!(!c.target.is_default);
        assert!(!c.shadow);
        assert_eq!(
            serde_json::to_value(&c.evidence).unwrap()["configuration_matches"],
            true
        );
        let raw = fs::read_to_string(dir.join("extra.json")).unwrap();
        fs::write(dir.join("extra.json"), raw.replace("19001", "19002")).unwrap();
        let changed = inspect_sources(
            &dir,
            Some("extra.json"),
            core(),
            Path::new("/fixture/state"),
            None,
            Version::V2,
            "1",
        );
        assert_eq!(changed.state, "caution");
        assert!(!changed.evidence.unwrap().configuration_matches);
    }
    #[test]
    fn writer_rejects_non_config_destinations_before_creating_any_file() {
        let root = tempfile::tempdir().unwrap();
        let dir = root.path().canonicalize().unwrap();
        for name in ["router.txt", "router", "router.json.bak"] {
            assert_eq!(
                write_test(&prepared(dir.join(name))),
                Err(Code::ConfigInvalid)
            );
        }
        assert_eq!(fs::read_dir(dir).unwrap().count(), 0);
    }
    #[test]
    fn selected_jsonc_legacy_flow_preserves_comments_and_exact_backup() {
        let root = tempfile::tempdir().unwrap();
        let dir = root.path().canonicalize().unwrap();
        let path = dir.join("router-extra.Jsonc");
        let original = br#"{
 // keep this comment
 "agent": {"build": {"model": "other/model"}},
 "provider": {"other": {"secret": "opaque"}},
}
"#;
        fs::write(&path, original).unwrap();
        let inspected = inspect_sources(
            &dir,
            Some("router-extra.Jsonc"),
            None,
            Path::new("/fixture/state"),
            None,
            Version::V1,
            "2",
        );
        assert_ne!(inspected.state, "error");
        assert_eq!(inspected.target.generation, "2");

        fs::write(dir.join("strict.json"), original).unwrap();
        let strict = inspect_sources(
            &dir,
            Some("strict.json"),
            None,
            Path::new("/fixture/state"),
            None,
            Version::V1,
            "2",
        );
        assert_eq!(strict.state, "error");

        let prepared = prepared(path.clone());
        assert!(String::from_utf8_lossy(&prepared.next).contains("// keep this comment"));
        write_test(&prepared).unwrap();
        let next = fs::read_to_string(&path).unwrap();
        assert!(next.contains("// keep this comment"));
        assert!(next.contains("\"secret\": \"opaque\""));
        assert!(next.contains("\"sluice\""));
        let backup = fs::read_dir(&dir)
            .unwrap()
            .map(|e| e.unwrap().path())
            .find(|p| p.extension().is_some_and(|x| x == "bak"))
            .unwrap();
        assert_eq!(fs::read(&backup).unwrap(), original);
        assert_eq!(fs::metadata(&backup).unwrap().mode() & 0o777, 0o600);
    }
    #[test]
    fn legacy_jsonc_publication_preserves_unknown_provider_members_and_custom_headers() {
        let root = tempfile::tempdir().unwrap();
        let dir = root.path().canonicalize().unwrap();
        let path = dir.join("router-extra.Jsonc");
        let original = br#"{
 // keep this comment
 "model": "openai/root-model",
 "default_agent": "builder",
 "agent": {"build": {"model": "other/model"}},
 "provider": {
   "other": {"secret": "opaque"},
   "local-router": {
     "options": {
       "baseURL": "http://127.0.0.1:1/v1",
       "apiKey": "{file:/old/data-token}",
       "headers": {"X-ModelRouter-Client": "old", "X-Custom": "CUSTOM_SENTINEL"}
     },
     "models": {
       "build": {"name": "old", "limit": {"context": 1, "output": 2}, "variants": {"high": {}}},
       "extra": {"name": "EXTRA_SENTINEL", "variants": {"x": {}}}
     },
     "unknown": {"keep": "UNKNOWN_SENTINEL"}
   }
 },
 "unknownRoot": "ROOT_SENTINEL"
}
"#;
        fs::write(&path, original).unwrap();
        write_test(&prepared(path.clone())).unwrap();

        let next = fs::read_to_string(&path).unwrap();
        for exact in [
            "// keep this comment",
            r#""X-Custom": "CUSTOM_SENTINEL""#,
            r#""extra": {"name": "EXTRA_SENTINEL", "variants": {"x": {}}}"#,
            r#""variants": {"high": {}}"#,
            r#""unknown": {"keep": "UNKNOWN_SENTINEL"}"#,
            r#""unknownRoot": "ROOT_SENTINEL""#,
            r#""model": "openai/root-model""#,
            r#""default_agent": "builder""#,
            r#""agent": {"build": {"model": "other/model"}}"#,
            r#""other": {"secret": "opaque"}"#,
        ] {
            assert!(next.contains(exact), "missing {exact}");
        }
        assert!(!next.contains("\"providers\""));
        let parsed: Value = document::parse(next.as_bytes(), document::Format::Jsonc)
            .unwrap()
            .value;
        assert_eq!(
            parsed["provider"]["sluice"]["options"]["baseURL"],
            "http://127.0.0.1:19002/v1"
        );
        assert_eq!(
            parsed["provider"]["sluice"]["options"]["headers"]["X-ModelRouter-Client"],
            "opencode"
        );
        assert_eq!(
            parsed["provider"]["sluice"]["models"]["build"]["name"],
            "build"
        );
        // The pre-rename entry is kept byte-intact.
        assert_eq!(
            parsed["provider"]["local-router"]["options"]["baseURL"],
            "http://127.0.0.1:1/v1"
        );
        assert_eq!(
            parsed["provider"]["local-router"]["options"]["headers"]["X-ModelRouter-Client"],
            "old"
        );
        assert_eq!(
            parsed["provider"]["local-router"]["models"]["build"]["name"],
            "old"
        );
        assert_eq!(
            parsed["provider"]["local-router"]["models"]["extra"]["name"],
            "EXTRA_SENTINEL"
        );
        assert_eq!(
            parsed["provider"]["local-router"]["unknown"]["keep"],
            "UNKNOWN_SENTINEL"
        );
        let backup = fs::read_dir(&dir)
            .unwrap()
            .map(|e| e.unwrap().path())
            .find(|p| p.extension().is_some_and(|x| x == "bak"))
            .unwrap();
        assert_eq!(fs::read(&backup).unwrap(), original);
        assert_eq!(fs::metadata(&backup).unwrap().mode() & 0o777, 0o600);
    }
    #[test]
    fn writer_updates_the_selected_json_without_touching_the_base_configuration() {
        let root = tempfile::tempdir().unwrap();
        let dir = root.path().canonicalize().unwrap();
        let base = dir.join("opencode.json");
        let selected = dir.join("router-extra.json");
        fs::write(&base, br#"{"keep":"base configuration"}"#).unwrap();
        fs::write(&selected, br#"{"agent":{"build":{"model":"other/model"}}}"#).unwrap();
        let p = prepared(selected.clone());
        assert_eq!(write_test(&p), Ok(()));
        let next: Value = serde_json::from_slice(&fs::read(&selected).unwrap()).unwrap();
        assert_eq!(
            next["provider"]["sluice"]["models"]["build"]["name"],
            "build"
        );
        assert_eq!(
            next["provider"]["sluice"]["models"]["build"]["limit"]["context"],
            200000
        );
        assert_eq!(next["agent"]["build"]["model"], "other/model");
        assert_eq!(
            fs::read(&base).unwrap(),
            br#"{"keep":"base configuration"}"#
        );
        let backups: Vec<_> = fs::read_dir(&dir)
            .unwrap()
            .map(|e| e.unwrap().path())
            .filter(|p| {
                p.file_name()
                    .unwrap()
                    .to_string_lossy()
                    .starts_with("router-extra.json.modelrouter-")
            })
            .collect();
        assert_eq!(backups.len(), 1);
        assert_eq!(
            fs::read(&backups[0]).unwrap(),
            br#"{"agent":{"build":{"model":"other/model"}}}"#
        );
        assert_eq!(fs::metadata(&backups[0]).unwrap().mode() & 0o777, 0o600);
    }
    #[test]
    fn writer_creates_a_selected_json_file_without_creating_a_base_configuration() {
        let root = tempfile::tempdir().unwrap();
        let dir = root.path().canonicalize().unwrap();
        let selected = dir.join("router-extra.json");
        let p = prepared(selected.clone());
        assert_eq!(write_test(&p), Ok(()));
        assert!(selected.is_file());
        assert!(!dir.join("opencode.json").exists());
        assert_eq!(fs::metadata(selected).unwrap().mode() & 0o777, 0o600);
    }
    #[test]
    fn writer_backs_up_exact_bytes_preserves_permissions_and_only_changes_local_router() {
        let dir = tempfile::tempdir().unwrap();
        let dir = dir.path().canonicalize().unwrap();
        let path = dir.join("opencode.json");
        let original=b"{\n \"agent\" : {\"coder\":{\"model\":\"other/model\"}},\n \"provider\": {\"other\":{\"secret\":\"opaque\"},\"local-router\":{}},\n \"enabled\": true\n}\n";
        fs::write(&path, original).unwrap();
        fs::set_permissions(&path, fs::Permissions::from_mode(0o640)).unwrap();
        let p = prepared(path.clone());
        write_test(&p).unwrap();
        assert_eq!(fs::read(&path).unwrap(), p.next);
        assert_eq!(fs::metadata(&path).unwrap().mode() & 0o777, 0o640);
        let backups: Vec<_> = fs::read_dir(&dir)
            .unwrap()
            .map(|e| e.unwrap().path())
            .filter(|p| p.extension().is_some_and(|x| x == "bak"))
            .collect();
        assert_eq!(backups.len(), 1);
        assert_eq!(fs::read(&backups[0]).unwrap(), original);
        assert_eq!(fs::metadata(&backups[0]).unwrap().mode() & 0o777, 0o600);
        let tree: Value = serde_json::from_slice(&fs::read(&path).unwrap()).unwrap();
        assert_eq!(tree["agent"]["coder"]["model"], "other/model");
        assert_eq!(tree["provider"]["other"]["secret"], "opaque");
    }
    #[test]
    fn writer_refuses_changed_mtime_even_when_bytes_are_unchanged() {
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().canonicalize().unwrap().join("opencode.json");
        fs::write(&path, b"{}").unwrap();
        let p = prepared(path.clone());
        fs::File::options()
            .write(true)
            .open(&path)
            .unwrap()
            .set_times(fs::FileTimes::new().set_modified(UNIX_EPOCH))
            .unwrap();
        assert_eq!(write_test(&p), Err(Code::OpencodeConflict));
        assert_eq!(fs::read(&path).unwrap(), b"{}");
        assert_eq!(fs::read_dir(path.parent().unwrap()).unwrap().count(), 1);
    }
    #[test]
    fn writer_new_file_is_private_and_existing_symlink_is_never_followed() {
        let dir = tempfile::tempdir().unwrap();
        let dir = dir.path().canonicalize().unwrap();
        let path = dir.join("opencode.json");
        let p = prepared(path.clone());
        write_test(&p).unwrap();
        assert_eq!(fs::metadata(&path).unwrap().mode() & 0o777, 0o600);
        let target = dir.join("other");
        fs::rename(&path, &target).unwrap();
        std::os::unix::fs::symlink(&target, &path).unwrap();
        assert!(read(&path).is_err());
        assert_eq!(fs::read(&target).unwrap(), p.next);
    }
    #[test]
    fn preview_read_rejects_symlink_ancestor_before_reading_redirected_contents() {
        let root = tempfile::tempdir().unwrap();
        let root = root.path().canonicalize().unwrap();
        fs::create_dir(root.join("private")).unwrap();
        fs::write(root.join("private/opencode.json"), b"SECRET").unwrap();
        std::os::unix::fs::symlink(root.join("private"), root.join("redirect")).unwrap();
        assert!(read(&root.join("redirect/opencode.json")).is_err());
    }
    #[test]
    fn writer_rejects_ancestor_redirect_even_to_the_original_directory() {
        let root = tempfile::tempdir().unwrap();
        let root = root.path().canonicalize().unwrap();
        fs::create_dir(root.join("config")).unwrap();
        let path = root.join("config/opencode.json");
        fs::write(&path, b"{}").unwrap();
        let p = prepared(path);
        fs::rename(root.join("config"), root.join("moved")).unwrap();
        std::os::unix::fs::symlink(root.join("moved"), root.join("config")).unwrap();
        assert!(write_test(&p).is_err());
        assert_eq!(fs::read(root.join("moved/opencode.json")).unwrap(), b"{}");
    }
    #[test]
    fn missing_target_publication_is_exclusive_even_after_staging() {
        let root = tempfile::tempdir().unwrap();
        let dir = Directory::open(&root.path().canonicalize().unwrap()).unwrap();
        fs::write(dir.path.join("stage"), b"new").unwrap();
        fs::write(dir.path.join("opencode.json"), b"concurrent creator").unwrap();
        assert!(publish(&dir, "stage", "opencode.json", true).is_err());
        assert_eq!(
            fs::read(dir.path.join("opencode.json")).unwrap(),
            b"concurrent creator"
        );
    }
    #[test]
    fn bound_parent_replacement_cannot_read_or_write_the_new_directory() {
        let root = tempfile::tempdir().unwrap();
        let root = root.path().canonicalize().unwrap();
        fs::create_dir(root.join("config")).unwrap();
        let path = root.join("config/opencode.json");
        fs::write(&path, b"{}").unwrap();
        let p = prepared(path.clone());
        fs::rename(root.join("config"), root.join("old")).unwrap();
        fs::create_dir(root.join("config")).unwrap();
        fs::write(&path, b"SECRET").unwrap();
        assert!(p.directory.read("opencode.json").is_err());
        assert!(write_test(&p).is_err());
        assert_eq!(fs::read(&path).unwrap(), b"SECRET");
        assert_eq!(fs::read(root.join("old/opencode.json")).unwrap(), b"{}");
    }
    #[test]
    fn commit_reserves_settings_and_adoption_through_await_and_releases_after_cancellation() {
        use std::{net::TcpListener, thread, time::Duration};
        for cancel in [false, true] {
            let root = tempfile::tempdir().unwrap();
            let root = root.path().canonicalize().unwrap();
            let core = Arc::new(CoreManager::new(root.join("logs")));
            let store = Arc::new(SettingsStore::new(root.clone(), root.join("gui"), core));
            let listener = TcpListener::bind("127.0.0.1:0").unwrap();
            let addr = listener.local_addr().unwrap();
            let mut settings = store.get().unwrap();
            settings.config_path = Some(root.join("config.toml").to_str().unwrap().into());
            settings.state_dir = Some(root.join("state").to_str().unwrap().into());
            store.set(settings.clone()).unwrap();
            let paths = store.core_paths().unwrap();
            fs::write(
                &paths.config,
                format!("schema_version=4\n[server]\ncontrol_addr='{addr}'"),
            )
            .unwrap();
            fs::create_dir(&paths.state).unwrap();
            fs::write(paths.state.join("control-token"), "A".repeat(43)).unwrap();
            fs::set_permissions(
                paths.state.join("control-token"),
                fs::Permissions::from_mode(0o600),
            )
            .unwrap();
            let directory = directory(&store).unwrap();
            fs::create_dir_all(&directory).unwrap();
            let path = directory.join("opencode.json");
            fs::write(&path, b"{}").unwrap();
            let mut p = prepared(path.clone());
            p.settings = settings.clone();
            p.paths = paths;
            let snapshot = serde_json::json!({"server_epoch":"test","config_revision":"r1","core":{"pid":123,"started_at":456},"settings":{"config_path":settings.config_path},"endpoints":[{"id":"build","context_limit":200000,"output_limit":100000,"capabilities":{"tools":true,"images":true,"reasoning":true}}]});
            p.generation = generation(&snapshot);
            let other = store.clone();
            let server = thread::spawn(move || {
                let (mut stream, _) = listener.accept().unwrap();
                let mut raw = vec![];
                while !raw.windows(4).any(|w| w == b"\r\n\r\n") {
                    let mut b = [0; 4096];
                    let n = stream.read(&mut b).unwrap();
                    assert!(n > 0);
                    raw.extend_from_slice(&b[..n]);
                }
                let mut next = other.get().unwrap();
                next.state_dir = Some(other.home().join("other-state").to_str().unwrap().into());
                assert_eq!(
                    other.set(next),
                    Err(crate::manager::ManagerError::from(Code::CoreRunning))
                );
                assert_eq!(
                    other.adopt(
                        other.home().join("other-config"),
                        other.home().join("other-state")
                    ),
                    Err(Code::CoreRunning)
                );
                if cancel {
                    thread::sleep(Duration::from_millis(150));
                } else {
                    let body = snapshot.to_string();
                    write!(
                        stream,
                        "HTTP/1.1 200 OK\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{body}",
                        body.len()
                    )
                    .unwrap();
                }
            });
            let plans = Plans::default();
            plans
                .0
                .lock()
                .unwrap()
                .select(Some(p.path.clone()), true, true)
                .unwrap();
            let result = tauri::async_runtime::block_on(async {
                if cancel {
                    tokio::select! {r=commit_prepared(&store,&p,&plans)=>r,_=tokio::time::sleep(Duration::from_millis(100))=>Err(Code::Timeout)}
                } else {
                    commit_prepared(&store, &p, &plans).await
                }
            });
            server.join().unwrap();
            assert_eq!(result, if cancel { Err(Code::Timeout) } else { Ok(()) });
            store.set(settings).unwrap();
            assert_eq!(
                fs::read(path).unwrap(),
                if cancel { b"{}".to_vec() } else { p.next }
            );
        }
    }
    #[test]
    fn router_entry_merges_capabilities_leafwise_for_both_versions() {
        let old_v1 = br#"{"provider":{"sluice":{"npm":"@ai-sdk/openai-compatible","options":{"baseURL":"http://127.0.0.1:1/v1","apiKey":"{env:PRIVATE_SENTINEL}","headers":{"X-ModelRouter-Client":"opencode","X-Custom":"CUSTOM_SENTINEL"}},"models":{"build":{"name":"old","tool_call":false,"modalities":{"input":["text"],"output":["text"],"note":"KEEP"},"variants":{"high":{}}}}}}}"#;
        let old_v2 = br#"{"providers":{"sluice":{"package":"@opencode/ai/providers/openai-compatible/responses","settings":{"baseURL":"http://127.0.0.1:1/v1","apiKey":"{env:PRIVATE_SENTINEL}"},"headers":{"X-ModelRouter-Client":"opencode","X-Custom":"CUSTOM_SENTINEL"},"models":{"build":{"name":"old","capabilities":{"tools":false,"input":["text"],"output":["text"],"reasoning":{"supported":false,"effort":"high"},"attachment":true},"variants":{"high":{}}}}}}}"#;
        for (version, raw) in [
            (Version::V1, old_v1.as_slice()),
            (Version::V2, old_v2.as_slice()),
        ] {
            let provider = generated(version);
            let old = Some((
                raw.to_vec(),
                Stamp {
                    dev: 0,
                    ino: 0,
                    mode: 0,
                    modified: UNIX_EPOCH,
                },
            ));
            let (next, _, lines) = provider_preview(
                old.as_ref(),
                &provider,
                version,
                version.providers(),
                document::Format::Json,
                editor::EntryOwnership::Proven,
            )
            .unwrap();
            assert_eq!(
                next,
                patch(raw, &provider, version, document::Format::Json).unwrap()
            );
            let text = lines.join("\n");
            for private in ["PRIVATE_SENTINEL", "{env:", "CUSTOM_SENTINEL"] {
                assert!(!text.contains(private), "preview leaked {private}: {text}");
            }
            let parsed: Value = serde_json::from_slice(&next).unwrap();
            let local = &parsed[version.providers()]["sluice"];
            let build = &local["models"]["build"];
            let images = match version {
                Version::V1 => {
                    assert_eq!(build["tool_call"], true);
                    assert_eq!(build["reasoning"], true);
                    assert_eq!(build["modalities"]["output"], json!(["text"]));
                    assert_eq!(build["modalities"]["note"], "KEEP");
                    build["modalities"]["input"] == json!(["text", "image"])
                }
                Version::V2 => {
                    assert_eq!(build["capabilities"]["tools"], true);
                    assert_eq!(build["capabilities"]["output"], json!(["text"]));
                    assert_eq!(build["capabilities"]["reasoning"]["supported"], true);
                    assert_eq!(build["capabilities"]["reasoning"]["effort"], "high");
                    assert_eq!(build["capabilities"]["attachment"], true);
                    build["capabilities"]["input"] == json!(["text", "image"])
                }
            };
            assert!(
                images,
                "{} should advertise the generated image input",
                version.providers()
            );
            assert_eq!(build["variants"], json!({"high": {}}));
            let custom = local["headers"]
                .get("X-Custom")
                .or_else(|| local["options"]["headers"].get("X-Custom"))
                .and_then(Value::as_str);
            assert_eq!(custom, Some("CUSTOM_SENTINEL"));
            let snapshot = json!({"endpoints":[{"id":"build","capabilities":{"tools":true,"images":true,"reasoning":true}}]});
            assert_eq!(
                editor::check_capabilities(&provider, version, &snapshot),
                Ok(())
            );
            let text_only = json!({"endpoints":[{"id":"build","capabilities":{"tools":true,"images":false,"reasoning":true}}]});
            assert_eq!(
                editor::check_capabilities(&provider, version, &text_only).err(),
                Some(Code::ConfigInvalid)
            );
        }
    }
    #[test]
    fn router_entry_refuses_incompatible_capability_shapes() {
        for (version, raw) in [
            (
                Version::V1,
                r#"{"provider":{"sluice":{"models":{"build":{"modalities":[]}}}}}"#.as_bytes(),
            ),
            (
                Version::V2,
                r#"{"providers":{"sluice":{"models":{"build":{"capabilities":[]}}}}}"#.as_bytes(),
            ),
            (
                Version::V2,
                r#"{"providers":{"sluice":{"models":{"build":{"capabilities":{"reasoning":true}}}}}}"#.as_bytes(),
            ),
        ] {
            let old = Some((
                raw.to_vec(),
                Stamp {
                    dev: 0,
                    ino: 0,
                    mode: 0,
                    modified: UNIX_EPOCH,
                },
            ));
            assert_eq!(
                provider_preview(
                    old.as_ref(),
                    &generated(version),
                    version,
                    version.providers(),
                    document::Format::Json,
                    editor::EntryOwnership::Proven,
                )
                .err(),
                Some(Code::OpencodeConflict),
                "{}",
                version.providers()
            );
        }
        let mut missing = generated(Version::V2);
        missing["models"]["build"]
            .as_object_mut()
            .unwrap()
            .remove("capabilities");
        assert_eq!(
            patch(b"{}", &missing, Version::V2, document::Format::Json).err(),
            Some(Code::OpencodeUnsupported)
        );
    }
    #[test]
    fn commit_refuses_a_candidate_whose_capabilities_drifted_after_preview() {
        use std::{net::TcpListener, thread};
        let root = tempfile::tempdir().unwrap();
        let root = root.path().canonicalize().unwrap();
        let core = Arc::new(CoreManager::new(root.join("logs")));
        let store = Arc::new(SettingsStore::new(root.clone(), root.join("gui"), core));
        let listener = TcpListener::bind("127.0.0.1:0").unwrap();
        let addr = listener.local_addr().unwrap();
        let mut settings = store.get().unwrap();
        settings.config_path = Some(root.join("config.toml").to_str().unwrap().into());
        settings.state_dir = Some(root.join("state").to_str().unwrap().into());
        store.set(settings.clone()).unwrap();
        let paths = store.core_paths().unwrap();
        fs::write(
            &paths.config,
            format!("schema_version=4\n[server]\ncontrol_addr='{addr}'"),
        )
        .unwrap();
        fs::create_dir(&paths.state).unwrap();
        fs::write(paths.state.join("control-token"), "A".repeat(43)).unwrap();
        fs::set_permissions(
            paths.state.join("control-token"),
            fs::Permissions::from_mode(0o600),
        )
        .unwrap();
        let directory = directory(&store).unwrap();
        fs::create_dir_all(&directory).unwrap();
        let path = directory.join("opencode.json");
        fs::write(&path, b"{}").unwrap();
        let mut p = prepared(path.clone());
        p.settings = settings.clone();
        p.paths = paths;
        // The approved candidate advertises image input; the live view after
        // the await is text-only. An unchanged generation must not authorize it.
        let snapshot = json!({"server_epoch":"test","config_revision":"r1","core":{"pid":123,"started_at":456},"settings":{"config_path":settings.config_path},"endpoints":[{"id":"build","context_limit":200000,"output_limit":100000,"capabilities":{"tools":true,"images":false,"reasoning":true}}]});
        p.generation = generation(&snapshot);
        let server = thread::spawn(move || {
            let (mut stream, _) = listener.accept().unwrap();
            let mut raw = vec![];
            while !raw.windows(4).any(|w| w == b"\r\n\r\n") {
                let mut b = [0; 4096];
                let n = stream.read(&mut b).unwrap();
                assert!(n > 0);
                raw.extend_from_slice(&b[..n]);
            }
            let body = snapshot.to_string();
            write!(
                stream,
                "HTTP/1.1 200 OK\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{body}",
                body.len()
            )
            .unwrap();
        });
        let plans = Plans::default();
        plans
            .0
            .lock()
            .unwrap()
            .select(Some(p.path.clone()), true, false)
            .unwrap();
        let result = tauri::async_runtime::block_on(commit_prepared(&store, &p, &plans));
        server.join().unwrap();
        assert_eq!(result, Err(Code::ConfigInvalid));
        assert_eq!(fs::read(&path).unwrap(), b"{}");
    }

    #[test]
    fn commit_refuses_a_candidate_whose_open_code_input_drifted_after_preview() {
        use std::{net::TcpListener, thread};
        let root = tempfile::tempdir().unwrap();
        let root = root.path().canonicalize().unwrap();
        let core = Arc::new(CoreManager::new(root.join("logs")));
        let store = Arc::new(SettingsStore::new(root.clone(), root.join("gui"), core));
        let listener = TcpListener::bind("127.0.0.1:0").unwrap();
        let addr = listener.local_addr().unwrap();
        let mut settings = store.get().unwrap();
        settings.config_path = Some(root.join("config.toml").to_str().unwrap().into());
        settings.state_dir = Some(root.join("state").to_str().unwrap().into());
        store.set(settings.clone()).unwrap();
        let paths = store.core_paths().unwrap();
        fs::write(
            &paths.config,
            format!("schema_version=4\n[server]\ncontrol_addr='{addr}'"),
        )
        .unwrap();
        fs::create_dir(&paths.state).unwrap();
        fs::write(paths.state.join("control-token"), "A".repeat(43)).unwrap();
        fs::set_permissions(
            paths.state.join("control-token"),
            fs::Permissions::from_mode(0o600),
        )
        .unwrap();
        let directory = directory(&store).unwrap();
        fs::create_dir_all(&directory).unwrap();
        let path = directory.join("opencode.json");
        fs::write(&path, b"{}").unwrap();
        // The approved candidate was generated with its current limits; the
        // live endpoint after the await declares a different input ceiling.
        // An unchanged generation must not authorize the stale preview.
        let mut candidate = generated(Version::V1);
        candidate["models"]["build"]["limit"]["input"] = json!(150000);
        let mut p = prepared(path.clone());
        p.settings = settings.clone();
        p.paths = paths;
        p.next = patch(b"{}", &candidate, Version::V1, document::Format::Json).unwrap();
        p.candidate = candidate;
        let snapshot = json!({"server_epoch":"test","config_revision":"r1","core":{"pid":123,"started_at":456},"settings":{"config_path":settings.config_path},"endpoints":[{"id":"build","open_code_limit":{"context":200000,"input":149999,"output":100000},"capabilities":{"tools":true,"images":true,"reasoning":true}}]});
        p.generation = generation(&snapshot);
        let server = thread::spawn(move || {
            let (mut stream, _) = listener.accept().unwrap();
            let mut raw = vec![];
            while !raw.windows(4).any(|w| w == b"\r\n\r\n") {
                let mut b = [0; 4096];
                let n = stream.read(&mut b).unwrap();
                assert!(n > 0);
                raw.extend_from_slice(&b[..n]);
            }
            let body = snapshot.to_string();
            write!(
                stream,
                "HTTP/1.1 200 OK\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{body}",
                body.len()
            )
            .unwrap();
        });
        let plans = Plans::default();
        plans
            .0
            .lock()
            .unwrap()
            .select(Some(p.path.clone()), true, false)
            .unwrap();
        let result = tauri::async_runtime::block_on(commit_prepared(&store, &p, &plans));
        server.join().unwrap();
        assert_eq!(result, Err(Code::ConfigInvalid));
        assert_eq!(fs::read(&path).unwrap(), b"{}");
    }

    #[test]
    fn check_recognizes_the_new_provider_and_requests_upgrade_for_legacy_only() {
        for version in [Version::V1, Version::V2] {
            let provider = generated(version);
            let dir = tempfile::tempdir().unwrap();
            let path = dir.path().join("opencode.json");
            fs::write(
                &path,
                serde_json::json!({(version.providers()): {"local-router": provider.clone()}})
                    .to_string(),
            )
            .unwrap();
            let legacy = inspect_dir(
                dir.path(),
                Some("127.0.0.1:19002"),
                Path::new("/fixture/state"),
                &["build".into()],
                version,
            );
            assert_eq!(legacy.state, "caution", "{version:?}");
            assert!(
                legacy
                    .details
                    .iter()
                    .any(|detail| detail.contains("local-router") && detail.contains("sluice")),
                "{:?}",
                legacy.details
            );
            assert!(legacy.evidence.unwrap().configuration_matches);

            fs::write(
                &path,
                serde_json::json!({(version.providers()): {"sluice": provider}}).to_string(),
            )
            .unwrap();
            let current = inspect_dir(
                dir.path(),
                Some("127.0.0.1:19002"),
                Path::new("/fixture/state"),
                &["build".into()],
                version,
            );
            assert_eq!(current.state, "good", "{version:?}");
            assert!(!current
                .details
                .iter()
                .any(|detail| detail.contains("local-router")));
        }
    }

    #[test]
    fn check_ignores_stale_legacy_and_flags_jsonc_shadow_by_either_prefix() {
        let dir = tempfile::tempdir().unwrap();
        let provider = generated(Version::V2);
        let mut stale = provider.clone();
        stale["settings"]["baseURL"] = serde_json::json!("http://127.0.0.1:1/v1");
        fs::write(
            dir.path().join("opencode.json"),
            serde_json::json!({"providers": {"sluice": provider.clone(), "local-router": stale}})
                .to_string(),
        )
        .unwrap();
        let both = inspect_dir(
            dir.path(),
            Some("127.0.0.1:19002"),
            Path::new("/fixture/state"),
            &["build".into()],
            Version::V2,
        );
        // A stale pre-rename entry is reported but does not make the canonical
        // integration fail; the writer never synchronizes it.
        assert_eq!(both.state, "good");
        assert!(both
            .details
            .iter()
            .any(|detail| detail.contains("local-router") && detail.contains("只读")));
        assert!(both.evidence.unwrap().configuration_matches);

        fs::write(
            dir.path().join("opencode.jsonc"),
            br#"{"provider":{"local-router":{"options":{"baseURL":"http://127.0.0.1:19002/v1"}}}}"#,
        )
        .unwrap();
        let shadow = inspect_dir(
            dir.path(),
            Some("127.0.0.1:19002"),
            Path::new("/fixture/state"),
            &["build".into()],
            Version::V2,
        );
        assert!(shadow.shadow);
    }

    #[test]
    fn check_distinguishes_the_retired_default_token_from_a_custom_reference() {
        for version in [Version::V1, Version::V2] {
            let dir = tempfile::tempdir().unwrap();
            let mut provider = generated(version);
            let old = format!(
                "{{file:/retired/{}/state/data-token}}",
                crate::paths::LEGACY_APP_DIR_NAME
            );
            let custom = format!("{{file:/custom/state/data-token}}");
            provider[version.options()]["apiKey"] = json!(old);
            fs::write(
                dir.path().join("opencode.json"),
                json!({(version.providers()): {ROUTER_PROVIDER: provider.clone()}}).to_string(),
            )
            .unwrap();
            let inspected = inspect_sources(
                dir.path(),
                None,
                Some(CheckCore {
                    addr: "127.0.0.1:19002",
                    routes: check_routes(&["build".into()]),
                    snapshot: None,
                }),
                Path::new("/fixture/state"),
                Some(&old),
                version,
                "1",
            );
            assert_eq!(inspected.state, "caution", "{version:?}");
            assert!(
                inspected
                    .details
                    .iter()
                    .any(|detail| detail.contains("迁移前") && detail.contains("sluice")),
                "{:?}",
                inspected.details
            );

            provider[version.options()]["apiKey"] = json!(custom);
            fs::write(
                dir.path().join("opencode.json"),
                json!({(version.providers()): {ROUTER_PROVIDER: provider}}).to_string(),
            )
            .unwrap();
            let custom = inspect_sources(
                dir.path(),
                None,
                Some(CheckCore {
                    addr: "127.0.0.1:19002",
                    routes: check_routes(&["build".into()]),
                    snapshot: None,
                }),
                Path::new("/fixture/state"),
                Some(&old),
                version,
                "1",
            );
            assert_eq!(custom.state, "caution", "{version:?}");
            assert!(
                custom
                    .details
                    .iter()
                    .any(|detail| detail.contains("自选路径")),
                "{:?}",
                custom.details
            );
            assert!(
                !custom
                    .details
                    .iter()
                    .any(|detail| detail.contains("迁移前")),
                "{:?}",
                custom.details
            );
        }
    }

    #[test]
    fn legacy_default_token_only_matches_the_default_state_directory() {
        let (root, store) = settings_store();
        let expected = format!(
            "{{file:{}/data-token}}",
            crate::paths::legacy_data_root(store.home())
                .join("state")
                .display()
        );
        assert_eq!(legacy_default_token(&store), Some(expected));

        let custom = root.path().join("custom");
        fs::create_dir_all(&custom).unwrap();
        store
            .adopt(custom.join("config.toml"), custom.join("state"))
            .unwrap();
        assert_eq!(legacy_default_token(&store), None);
    }

    #[test]
    fn preview_updates_only_the_canonical_entry_from_a_retired_token_reference() {
        for version in [Version::V1, Version::V2] {
            let mut provider = generated(version);
            let old = format!(
                "{{file:/retired/{}/state/data-token}}",
                crate::paths::LEGACY_APP_DIR_NAME
            );
            let new = provider[version.options()]["apiKey"].clone();
            provider[version.options()]["apiKey"] = json!(old);
            let legacy = LEGACY_ROUTER_PROVIDERS[0];
            let current = json!({
                (version.providers()): {
                    ROUTER_PROVIDER: provider.clone(),
                    (legacy): provider,
                }
            });
            let fields = editor::merge_provider(
                &current,
                &generated(version),
                version,
                editor::EntryOwnership::Proven,
            )
            .unwrap();
            let token_fields: Vec<_> = fields
                .iter()
                .filter(|field| field.path.last().is_some_and(|key| key == "apiKey"))
                .collect();
            assert_eq!(token_fields.len(), 1, "{version:?}");
            assert_eq!(
                token_fields[0].path,
                vec![
                    version.providers().to_string(),
                    ROUTER_PROVIDER.to_string(),
                    version.options().to_string(),
                    "apiKey".to_string()
                ],
                "{version:?}"
            );
            assert_eq!(token_fields[0].before, Some(old.into()), "{version:?}");
            assert_eq!(token_fields[0].after, Some(new), "{version:?}");
            assert!(
                !fields
                    .iter()
                    .any(|field| field.path.iter().any(|part| part == legacy)),
                "{version:?}"
            );
        }
    }

    #[test]
    fn provider_preview_new_file_writes_only_the_new_provider() {
        for version in [Version::V1, Version::V2] {
            let (next, _, lines) = provider_preview(
                None,
                &generated(version),
                version,
                version.providers(),
                document::Format::Json,
                editor::EntryOwnership::Proven,
            )
            .unwrap();
            let parsed: Value = serde_json::from_slice(&next).unwrap();
            assert!(parsed[version.providers()]["sluice"].is_object());
            assert!(parsed[version.providers()].get("local-router").is_none());
            let text = lines.join("\n");
            assert!(text.contains("sluice"), "{text}");
            assert!(!text.contains("PRIVATE"));
        }
    }

    #[test]
    fn provider_write_keeps_durable_ownership_and_refuses_a_changed_entry() {
        let (root, store) = settings_store();
        let dir = root.path().join("opencode");
        fs::create_dir_all(&dir).unwrap();
        let dir = dir.canonicalize().unwrap();
        let path = dir.join("opencode.json");
        fs::write(&path, br#"{"theme":"dark"}"#).unwrap();

        let first = prepared_at(&store, &path);
        assert_eq!(first.ownership, editor::EntryOwnership::Absent);
        assert!(!write(&store, &first).unwrap().is_empty());
        let saved: Value = serde_json::from_slice(&fs::read(&path).unwrap()).unwrap();
        assert!(saved["provider"]["sluice"].is_object());
        assert_eq!(saved["theme"], "dark");

        // A later preview proves the non-empty entry with the completed record,
        // even after an unrelated member was added to the same file.
        let mut with_legacy = saved.clone();
        with_legacy["provider"]["local-router"] = json!({"models": {}});
        fs::write(&path, serde_json::to_vec_pretty(&with_legacy).unwrap()).unwrap();
        let second = prepared_at(&store, &path);
        assert_eq!(second.ownership, editor::EntryOwnership::Proven);
        // The pre-rename entry is not part of this write; an unchanged
        // canonical entry produces no fields and never rewrites the alias.
        assert!(second.fields.is_empty());
        let synced: Value = serde_json::from_slice(&fs::read(&path).unwrap()).unwrap();
        assert_eq!(synced["provider"]["local-router"], json!({"models": {}}));
        assert!(synced["provider"]["sluice"].is_object());

        // A recorded leaf that no longer matches reverts to foreign content:
        // preview refuses instead of adopting or overwriting it.
        let mut tampered = synced.clone();
        tampered["provider"]["sluice"]["options"]["baseURL"] = json!("http://127.0.0.1:1/v1");
        let tampered = serde_json::to_vec_pretty(&tampered).unwrap();
        fs::write(&path, &tampered).unwrap();
        let (raw, stamp) = read(&path).unwrap().unwrap();
        let current = document::parse(&raw, document::Format::Json).unwrap().value;
        assert_eq!(
            editor::new_entry_ownership(
                &store,
                &path,
                &Directory::open(&dir).unwrap().identity().unwrap(),
                &current,
                Version::V1,
            ),
            Ok(editor::EntryOwnership::Absent)
        );
        assert_eq!(
            provider_preview(
                Some(&(raw, stamp)),
                &generated(Version::V1),
                Version::V1,
                Version::V1.providers(),
                document::Format::Json,
                editor::EntryOwnership::Absent,
            )
            .err(),
            Some(Code::OpencodeConflict)
        );
        assert_eq!(fs::read(&path).unwrap(), tampered);
    }

    #[test]
    fn provider_write_refuses_a_jsonc_override_created_after_preview() {
        let (root, store) = settings_store();
        let dir = root.path().join("opencode");
        fs::create_dir_all(&dir).unwrap();
        let dir = dir.canonicalize().unwrap();
        let path = dir.join("opencode.json");
        fs::write(&path, br#"{"theme":"dark"}"#).unwrap();
        let prepared = prepared_at(&store, &path);
        assert!(prepared.sibling.is_some());

        // Absence was part of the approved evidence, so a JSONC override that
        // appears later refuses the whole transaction.
        fs::write(
            dir.join("opencode.jsonc"),
            br#"{"providers":{"sluice":{"models":{"build":{}}}}}"#,
        )
        .unwrap();
        assert_eq!(write(&store, &prepared), Err(Code::OpencodeConflict));
        assert_eq!(fs::read(&path).unwrap(), br#"{"theme":"dark"}"#);
    }

    #[test]
    fn provider_preview_error_contract_is_ordered_and_generic() {
        let stamp = Stamp {
            dev: 0,
            ino: 0,
            mode: 0,
            modified: UNIX_EPOCH,
        };
        // Policy is checked before the entry is parsed, so a disabled router
        // can never be re-enabled by writing over it.
        let disabled = Some((
            br#"{"disabled_providers":["sluice"],"providers":{"other":{"apiKey":"PRIVATE_SENTINEL"}}}"#.to_vec(),
            stamp.clone(),
        ));
        assert_eq!(
            provider_preview(
                disabled.as_ref(),
                &generated(Version::V2),
                Version::V2,
                "providers",
                document::Format::Json,
                editor::EntryOwnership::Absent,
            )
            .err(),
            Some(Code::OpencodeConflict)
        );
        // An unreadable current document is a generic configuration error and
        // never echoes content.
        let broken = Some((b"{ PRIVATE_SENTINEL".to_vec(), stamp.clone()));
        assert_eq!(
            provider_preview(
                broken.as_ref(),
                &generated(Version::V2),
                Version::V2,
                "providers",
                document::Format::Json,
                editor::EntryOwnership::Absent,
            )
            .err(),
            Some(Code::ConfigInvalid)
        );
        // A non-object fragment and an unsupported package keep their own codes.
        assert_eq!(
            provider_preview(
                None,
                &json!([]),
                Version::V2,
                "providers",
                document::Format::Json,
                editor::EntryOwnership::Absent,
            )
            .err(),
            Some(Code::ConfigInvalid)
        );
        let mut foreign = generated(Version::V2);
        foreign["package"] = json!("other/gateway");
        assert_eq!(
            provider_preview(
                None,
                &foreign,
                Version::V2,
                "providers",
                document::Format::Json,
                editor::EntryOwnership::Absent,
            )
            .err(),
            Some(Code::OpencodeUnsupported)
        );

        // The header distinguishes creating, updating, and creating a file;
        // field lines stay value-redacted.
        let (_, _, created) = provider_preview(
            None,
            &generated(Version::V2),
            Version::V2,
            "providers",
            document::Format::Json,
            editor::EntryOwnership::Absent,
        )
        .unwrap();
        assert!(created[0].contains("将写入 providers.sluice"));
        let (next, _, added) = provider_preview(
            Some(&(br#"{"providers":{}}"#.to_vec(), stamp.clone())),
            &generated(Version::V2),
            Version::V2,
            "providers",
            document::Format::Json,
            editor::EntryOwnership::Absent,
        )
        .unwrap();
        assert!(added[0].contains("将新增 providers.sluice"));
        let (_, _, updated) = provider_preview(
            Some(&(next, stamp)),
            &generated(Version::V2),
            Version::V2,
            "providers",
            document::Format::Json,
            editor::EntryOwnership::Proven,
        )
        .unwrap();
        assert!(updated[0].contains("将更新 providers.sluice"));
        let text = updated.join("\n");
        assert!(!text.contains("127.0.0.1"), "{text}");
        assert!(!text.contains("{file:"), "{text}");
    }
}

#[cfg(test)]
mod evidence_tests {
    use super::*;
    #[test]
    fn test_check_fingerprint_excludes_key_path_and_unrelated_fields() {
        let first = serde_json::json!({"options":{"baseURL":"http://127.0.0.1:8787/v1","apiKey":"{file:/PRIVATE_A/data-token}","headers":{"X-ModelRouter-Client":"opencode","Authorization":"SECRET_A"}},"models":{"build":{"name":"First"}},"unrelated":"SECRET_A"});
        let mut changed = first.clone();
        changed["options"]["apiKey"] = serde_json::json!("{file:/PRIVATE_B/data-token}");
        changed["options"]["headers"]["Authorization"] = serde_json::json!("SECRET_B");
        changed["models"]["build"]["name"] = serde_json::json!("Other");
        let a = fingerprint_projection(&first, Version::V1);
        let b = fingerprint_projection(&changed, Version::V1);
        assert_eq!(a, b);
        let raw = a.to_string();
        assert!(!raw.contains("PRIVATE") && !raw.contains("SECRET"));
        changed["models"]["another"] = serde_json::json!({});
        assert_ne!(a, fingerprint_projection(&changed, Version::V1));
    }
    #[test]
    fn test_check_read_error_not_absent() {
        let dir = tempfile::tempdir().unwrap();
        fs::write(dir.path().join("opencode.json"), "broken SECRET").unwrap();
        let c = inspect_dir(
            dir.path(),
            Some("127.0.0.1:8787"),
            Path::new("/synthetic"),
            &[],
            Version::V1,
        );
        assert_eq!(c.state, "error");
        assert!(c.evidence.is_none());
    }
}

#[cfg(test)]
mod drift_tests {
    use super::*;
    #[test]
    fn test_client_diagnostic_config_edited_after_check_jsonc() {
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("opencode.json");
        let raw=br#"{"unrelated":"KEEP","provider":{"sluice":{"options":{"baseURL":"http://127.0.0.1:8787/v1","apiKey":"{file:/synthetic/data-token}","headers":{"X-ModelRouter-Client":"opencode"}},"models":{"build":{"limit":{"context":200000,"output":100000}}}}}}"#;
        fs::write(&path, raw).unwrap();
        let before = inspect_dir(
            dir.path(),
            Some("127.0.0.1:8787"),
            Path::new("/synthetic"),
            &["build".into()],
            Version::V1,
        );
        assert_eq!(before.state, "good");
        fs::write(dir.path().join("opencode.jsonc"),br#"{"provider":{"sluice":{"options":{"headers":{"X-ModelRouter-Client":"unknown"}}}}}"#).unwrap();
        let after = inspect_dir(
            dir.path(),
            Some("127.0.0.1:8787"),
            Path::new("/synthetic"),
            &["build".into()],
            Version::V1,
        );
        assert!(after.shadow);
        assert_ne!(
            before.evidence.unwrap().provider_fingerprint,
            after.evidence.unwrap().provider_fingerprint
        );
        assert_eq!(fs::read(path).unwrap(), raw);
    }
}

#[cfg(test)]
mod marker_validation_tests {
    use super::*;
    #[test]
    fn invalid_or_duplicate_client_marker_is_actionable_while_missing_is_compatible() {
        for version in [Version::V1, Version::V2] {
            for (headers, want) in [
                (serde_json::json!({}), "good"),
                (
                    serde_json::json!({"X-ModelRouter-Client":"opencode"}),
                    "good",
                ),
                (
                    serde_json::json!({"X-ModelRouter-Client":"unknown"}),
                    "caution",
                ),
                (serde_json::json!({"X-ModelRouter-Client":42}), "caution"),
                (
                    serde_json::json!({"X-ModelRouter-Client":"opencode","x-modelrouter-client":"opencode"}),
                    "caution",
                ),
            ] {
                let dir = tempfile::tempdir().unwrap();
                let options = serde_json::json!({"baseURL":"http://127.0.0.1:8787/v1","apiKey":"{file:/synthetic/data-token}"});
                let models =
                    serde_json::json!({"build":{"limit":{"context":200000,"output":100000}}});
                let tree = if version == Version::V1 {
                    let mut options = options;
                    options["headers"] = headers;
                    serde_json::json!({"provider":{"sluice":{"options":options,"models":models}}})
                } else {
                    serde_json::json!({"providers":{"sluice":{"settings":options,"headers":headers,"models":models}}})
                };
                fs::write(
                    dir.path().join("opencode.json"),
                    serde_json::to_vec(&tree).unwrap(),
                )
                .unwrap();
                let c = inspect_dir(
                    dir.path(),
                    Some("127.0.0.1:8787"),
                    Path::new("/synthetic"),
                    &["build".into()],
                    version,
                );
                assert_eq!(c.state, want, "{tree}");
            }
        }
    }
}
