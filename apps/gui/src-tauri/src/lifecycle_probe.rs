//! DEBUG-only native fixture boundary. No renderer-supplied paths or processes.
//! This context is separate from C4 and from Go's strict fixture marker.
mod containment;
mod coordinator;
mod fixed_stdio;
use crate::{
    error::Code,
    manager::hash::sha256_reader,
    settings::{RouterSource, Settings},
};
pub(crate) use fixed_stdio::FixedStdio;
use serde::{Deserialize, Serialize};
use std::{
    collections::BTreeMap,
    ffi::CString,
    fs::{self, File},
    io::{Read, Seek, SeekFrom},
    os::{
        fd::{AsRawFd, FromRawFd},
        unix::fs::MetadataExt,
    },
    path::{Path, PathBuf},
    process::Command,
    sync::{
        atomic::{AtomicBool, AtomicU64, AtomicU8, Ordering},
        Arc,
    },
};
use tauri::Manager;

pub const IDENTIFIER: &str = "local.sluice.gui.lifecycle-fixture";
const MODE: &str = "lifecyclefixture";
const LIMIT: usize = 64 * 1024;
pub fn requested() -> bool {
    std::env::var_os("GUI_LIFECYCLE_ROOT").is_some()
        || std::env::var_os("GUI_LIFECYCLE_INSTANCE").is_some()
}
pub fn guard_identifier(identifier: &str, has_context: bool) -> Result<(), Code> {
    if (identifier == IDENTIFIER) != has_context {
        return invalid();
    }
    Ok(())
}
fn invalid<T>() -> Result<T, Code> {
    Err(Code::SettingsInvalid)
}
fn hex(s: &str, n: usize) -> bool {
    s.len() == n
        && s.bytes()
            .all(|b| b.is_ascii_digit() || (b'a'..=b'f').contains(&b))
}
fn hash(raw: &[u8]) -> Result<String, Code> {
    sha256_reader(raw).map_err(|_| Code::Io)
}
fn decode<T: serde::de::DeserializeOwned>(raw: &[u8]) -> Result<T, Code> {
    if raw.is_empty() || raw.len() > LIMIT || !crate::manager::no_duplicate_keys(raw) {
        return invalid();
    }
    serde_json::from_slice(raw).map_err(|_| Code::SettingsInvalid)
}

#[derive(Clone, Debug, Deserialize, Serialize, PartialEq, Eq)]
#[serde(deny_unknown_fields)]
struct Binding {
    schema_version: u32,
    test: bool,
    build_mode: String,
    nonce: String,
    trial_root: PathBuf,
    home: PathBuf,
    runtime_root: PathBuf,
    config_path: PathBuf,
    state_dir: PathBuf,
    device: u64,
    inode: u64,
    uid: u32,
}
#[derive(Clone, Debug, Deserialize, Serialize, PartialEq, Eq)]
#[serde(deny_unknown_fields)]
pub(crate) struct Source {
    schema_version: u32,
    kind: String,
    test: bool,
    build_mode: String,
    binding_sha256: String,
    version: String,
    source_commit: String,
    source_tree_sha256: String,
    source_dirty: bool,
    build_stamp: String,
    router_sha256: String,
    router_code_sha256: String,
    gui_sha256: String,
    contract_sha256: String,
    pairing_sha256: String,
}
impl Source {
    fn validate(&self, binding: &str) -> Result<(), Code> {
        if self.schema_version != 1
            || self.kind != "lifecycle_fixture_app"
            || !self.test
            || self.build_mode != MODE
            || self.binding_sha256 != binding
            || !self.source_dirty
            || !hex(&self.source_commit, 40)
            || ![
                &self.binding_sha256,
                &self.source_tree_sha256,
                &self.router_sha256,
                &self.router_code_sha256,
                &self.gui_sha256,
                &self.contract_sha256,
            ]
            .iter()
            .all(|h| hex(h, 64))
            || ![&self.version, &self.build_stamp]
                .iter()
                .all(|s| !s.is_empty() && s.len() <= 128 && !s.chars().any(char::is_control))
            || !self.pairing_sha256.is_empty() && !hex(&self.pairing_sha256, 64)
        {
            return invalid();
        }
        Ok(())
    }
}
#[derive(Clone, Debug, Deserialize, Serialize, PartialEq, Eq)]
#[serde(deny_unknown_fields)]
struct Native {
    schema_version: u32,
    kind: String,
    test: bool,
    build_mode: String,
    binding_sha256: String,
    nonce: String,
    app: PathBuf,
    gui_sha256: String,
    source_tree_sha256: String,
    child_policy_sha256: String,
    child_policy_parameters_sha256: String,
    parent_controls_sha256: String,
    gui_instance: String,
    exit_fd: i32,
    exit_device: u64,
    exit_inode: u64,
    // A fixed mode, chosen by the private launcher, never a renderer option.
    entry: Entry,
}
#[derive(Clone, Copy, Debug, Deserialize, Serialize, PartialEq, Eq)]
#[serde(rename_all = "snake_case")]
pub enum Entry {
    PathsOnly,
    Observe,
    Quit,
    ScheduleIdle,
    CoreControls,
}
#[derive(Clone, Debug)]
pub struct Guard {
    binding: Binding,
    native: Native,
    source: Source,
    binding_hash: String,
    native_hash: String,
    mounted: Arc<AtomicBool>,
    injected: Arc<AtomicBool>,
    root_handle: Arc<File>,
    started: std::time::Instant,
    events: Arc<AtomicU64>,
    exit_writer: Option<Arc<File>>,
    exit_notifications: Arc<AtomicU8>,
    exit_lost: Arc<AtomicU8>,
    coordinator: Option<Arc<coordinator::Channel>>,
    last_core: Arc<std::sync::Mutex<Option<(u32, u64)>>>,
}
impl PartialEq for Guard {
    fn eq(&self, other: &Self) -> bool {
        self.binding == other.binding
            && self.native == other.native
            && self.binding_hash == other.binding_hash
            && self.native_hash == other.native_hash
    }
}
impl Eq for Guard {}

/// Resolve every component with nofollow. Only the fixture subtree must be
/// private; ancestor identities are checked against their opened descriptors.
fn open(root: &Path, path: &Path, directory: bool) -> Result<File, Code> {
    if path
        .as_os_str()
        .as_encoded_bytes()
        .windows(3)
        .any(|w| w == b"/./")
        || path
            .as_os_str()
            .as_encoded_bytes()
            .windows(2)
            .any(|w| w == b"//")
        || !root.is_absolute()
        || !path.starts_with(root)
        || path.components().any(|c| {
            matches!(
                c,
                std::path::Component::ParentDir | std::path::Component::CurDir
            )
        })
    {
        return invalid();
    }
    let mut parent = File::open("/").map_err(|_| Code::Io)?;
    let mut absolute = PathBuf::from("/");
    let parts = path.components().skip(1).collect::<Vec<_>>();
    for (i, part) in parts.iter().enumerate() {
        absolute.push(part.as_os_str());
        let before = fs::symlink_metadata(&absolute).map_err(|_| Code::SettingsInvalid)?;
        let is_dir = i + 1 < parts.len() || directory;
        let name =
            CString::new(part.as_os_str().as_encoded_bytes()).map_err(|_| Code::SettingsInvalid)?;
        let flags = libc::O_RDONLY
            | libc::O_NOFOLLOW
            | libc::O_NONBLOCK
            | libc::O_CLOEXEC
            | if is_dir { libc::O_DIRECTORY } else { 0 };
        let fd = unsafe { libc::openat(parent.as_raw_fd(), name.as_ptr(), flags) };
        if fd < 0 {
            return invalid();
        }
        let file = unsafe { File::from_raw_fd(fd) };
        let meta = file.metadata().map_err(|_| Code::Io)?;
        if (before.dev(), before.ino()) != (meta.dev(), meta.ino())
            || before.file_type().is_symlink()
            || is_dir != meta.is_dir()
            || !is_dir && !meta.is_file()
            || absolute.starts_with(root)
                && (meta.uid() != unsafe { libc::getuid() }
                    || meta.mode() & 0o7000 != 0
                    || meta.mode() & 0o077 != 0
                    || is_dir && meta.mode() & 0o7777 != 0o700
                    || !is_dir && meta.nlink() != 1)
        {
            return invalid();
        }
        parent = file;
    }
    Ok(parent)
}
fn read(root: &Path, path: &Path, limit: usize) -> Result<Vec<u8>, Code> {
    let mut f = open(root, path, false)?;
    let before = f.metadata().map_err(|_| Code::Io)?;
    if before.mode() & 0o7777 != 0o600 {
        return invalid();
    }
    let mut raw = Vec::new();
    f.by_ref()
        .take(limit as u64 + 1)
        .read_to_end(&mut raw)
        .map_err(|_| Code::Io)?;
    let after = open(root, path, false)?.metadata().map_err(|_| Code::Io)?;
    if raw.len() > limit
        || (
            before.dev(),
            before.ino(),
            before.len(),
            before.mtime(),
            before.mtime_nsec(),
        ) != (
            after.dev(),
            after.ino(),
            after.len(),
            after.mtime(),
            after.mtime_nsec(),
        )
    {
        return invalid();
    }
    Ok(raw)
}

// Bounded Mach-O64 __go_buildinfo reader for our known Darwin/arm64 Go inputs.
// The framing/inline-string format is Go debug/buildinfo's >=1.18 format.
// This deliberately does not recognize scripts, fat binaries, old pointer
// formats or arbitrary rewritten executable images as fixture-capable.
pub(crate) fn go_facts(file: &mut File) -> Result<BTreeMap<String, String>, Code> {
    fn u32at(b: &[u8], i: usize) -> Result<u32, Code> {
        Ok(u32::from_le_bytes(
            b.get(i..i + 4)
                .ok_or(Code::Protocol)?
                .try_into()
                .map_err(|_| Code::Protocol)?,
        ))
    }
    fn u64at(b: &[u8], i: usize) -> Result<u64, Code> {
        Ok(u64::from_le_bytes(
            b.get(i..i + 8)
                .ok_or(Code::Protocol)?
                .try_into()
                .map_err(|_| Code::Protocol)?,
        ))
    }
    file.rewind().map_err(|_| Code::Io)?;
    let mut header = [0u8; 32];
    file.read_exact(&mut header).map_err(|_| Code::Protocol)?;
    if u32at(&header, 0)? != 0xfeedfacf || u32at(&header, 4)? != 0x0100000c {
        return Err(Code::Protocol);
    }
    let n = u32at(&header, 16)? as usize;
    let size = u32at(&header, 20)? as usize;
    if n > 1024 || size > 1024 * 1024 {
        return Err(Code::Protocol);
    }
    let mut commands = vec![0u8; size];
    file.read_exact(&mut commands).map_err(|_| Code::Protocol)?;
    let mut pos = 0;
    let mut section = None;
    for _ in 0..n {
        let kind = u32at(&commands, pos)?;
        let len = u32at(&commands, pos + 4)? as usize;
        if len < 8 || pos.checked_add(len).is_none_or(|end| end > commands.len()) {
            return Err(Code::Protocol);
        }
        if kind == 0x19 {
            let count = u32at(&commands, pos + 64)? as usize;
            if len < 72 || count > (len - 72) / 80 {
                return Err(Code::Protocol);
            }
            for i in 0..count {
                let p = pos + 72 + i * 80;
                if commands.get(p..p + 16) == Some(b"__go_buildinfo\0\0") {
                    if section.is_some() {
                        return Err(Code::Protocol);
                    }
                    section = Some((
                        u32at(&commands, p + 48)? as u64,
                        u64at(&commands, p + 40)? as usize,
                    ));
                }
            }
        }
        pos += len;
    }
    let (offset, len) = section.ok_or(Code::Protocol)?;
    if !(32..=LIMIT).contains(&len) {
        return Err(Code::Protocol);
    }
    file.seek(SeekFrom::Start(offset)).map_err(|_| Code::Io)?;
    let mut raw = vec![0u8; len];
    file.read_exact(&mut raw).map_err(|_| Code::Protocol)?;
    if &raw[..14] != b"\xff Go buildinf:" || raw[14] != 8 || raw[15] != 2 {
        return Err(Code::Protocol);
    }
    fn string<'a>(raw: &mut &'a [u8]) -> Result<&'a [u8], Code> {
        let mut n = 0usize;
        let mut used = 0;
        for (i, b) in raw.iter().take(10).enumerate() {
            if i * 7 >= usize::BITS as usize {
                return Err(Code::Protocol);
            }
            if i == 9 && *b > 1 {
                return Err(Code::Protocol);
            }
            n |= ((b & 127) as usize) << (i * 7);
            used = i + 1;
            if b & 128 == 0 {
                break;
            }
            if i == 9 {
                return Err(Code::Protocol);
            }
        }
        let end = used.checked_add(n).ok_or(Code::Protocol)?;
        let value = raw.get(used..end).ok_or(Code::Protocol)?;
        *raw = raw.get(end..).ok_or(Code::Protocol)?;
        Ok(value)
    }
    let mut rest = &raw[32..];
    let version = string(&mut rest)?;
    let framed = string(&mut rest)?;
    if version.is_empty() || framed.len() < 33 || framed[framed.len() - 17] != b'\n' {
        return Err(Code::Protocol);
    }
    let module = std::str::from_utf8(framed.get(16..framed.len() - 16).ok_or(Code::Protocol)?)
        .map_err(|_| Code::Protocol)?;
    let mut facts = BTreeMap::new();
    for line in module.lines() {
        if let Some((k, v)) = line.strip_prefix("build\t").and_then(|s| s.split_once('=')) {
            if facts.insert(k.into(), v.into()).is_some() {
                return Err(Code::Protocol);
            }
        } else if let Some(path) = line.strip_prefix("path\t") {
            if facts.insert("path".into(), path.into()).is_some() {
                return Err(Code::Protocol);
            }
        }
    }
    Ok(facts)
}
/// The module that owns one complete fixture command path. A path and its
/// linker facts always move together; the current Sluice build and the two
/// historical router generations stay readable without accepting a mixture.
fn fixture_module(path: &str) -> Option<&'static str> {
    match path {
        "sluice/cmd/sluice" => Some("sluice"),
        "model-router/cmd/model-router" | "model-router/cmd/router" => Some("model-router"),
        "local-llm-router/cmd/router" => Some("local-llm-router"),
        _ => None,
    }
}

fn fixture_facts(facts: &BTreeMap<String, String>, source: &Source) -> Result<(), Code> {
    let mut values = BTreeMap::new();
    let flags = facts.get("-ldflags").ok_or(Code::SettingsInvalid)?;
    // Go's canonical BuildInfo may quote the entire settings value. Decode
    // exactly that JSON/Go-compatible ASCII string; never trim arbitrary quotes.
    let decoded;
    let flags = if flags.starts_with('"') {
        decoded = serde_json::from_str::<String>(flags).map_err(|_| Code::SettingsInvalid)?;
        decoded.as_str()
    } else {
        flags.as_str()
    };
    // Our fixed fixture recipe has unquoted assignments after the whole
    // BuildInfo value is decoded. Embedded shell quoting is ambiguous here;
    // do not mine apparent -X text from another linker's argument.
    if flags.chars().any(|c| matches!(c, '\'' | '"' | '\\')) {
        return invalid();
    }
    let mut words = flags.split_ascii_whitespace();
    while let Some(word) = words.next() {
        let assignment = if word == "-X" {
            Some(words.next().ok_or(Code::SettingsInvalid)?)
        } else {
            word.strip_prefix("-X=")
        };
        if let Some(assignment) = assignment {
            let (key, value) = assignment.split_once('=').ok_or(Code::SettingsInvalid)?;
            if key.is_empty() || value.is_empty() || values.insert(key, value).is_some() {
                return invalid();
            }
        }
    }
    let module = facts
        .get("path")
        .and_then(|path| fixture_module(path))
        .ok_or(Code::SettingsInvalid)?;
    let value = |suffix: &str| values.get(format!("{module}/{suffix}").as_str()).copied();
    if !facts.get("-tags").is_some_and(|s| {
        s.split(|c: char| c == ',' || c.is_ascii_whitespace())
            .any(|t| t == MODE)
    }) || facts.get("vcs.revision") != Some(&source.source_commit)
        || facts.get("vcs.modified").map(String::as_str) != Some("true")
        || value("internal/app.Version") != Some(source.version.as_str())
        || value("internal/app.Commit") != Some(source.source_commit.as_str())
        || value("internal/coreruntime.fixtureSourceSHA256")
            != Some(source.source_tree_sha256.as_str())
    {
        return invalid();
    }
    Ok(())
}

// Native execution admission is separate from the truthful static fact reader.
fn native_facts(facts: &BTreeMap<String, String>, source: &Source) -> Result<(), Code> {
    fixture_facts(facts, source)?;
    if facts.get("CGO_ENABLED").map(String::as_str) != Some("1") {
        return Err(Code::Unsupported);
    }
    Ok(())
}
fn native_launch<T>(
    facts: &BTreeMap<String, String>,
    source: &Source,
    effect: impl FnOnce() -> Result<T, Code>,
) -> Result<T, Code> {
    native_facts(facts, source)?;
    effect()
}

#[derive(Clone, Copy)]
pub enum ExitEvent {
    OrdinaryQuit,
    Requested,
    Exited,
}
struct ExitNotifier {
    writer: Arc<File>,
    sent: Arc<AtomicU8>,
    lost: Arc<AtomicU8>,
}
static EXIT_OBSERVER: std::sync::OnceLock<ExitNotifier> = std::sync::OnceLock::new();
/// Callback path: no state-manager lock, root lookup, allocation, log or ACK.
pub fn observe_exit(event: ExitEvent) -> Result<(), Code> {
    if let Some(observer) = EXIT_OBSERVER.get() {
        notify_pipe(&observer.writer, &observer.sent, &observer.lost, event)
    } else {
        Ok(())
    }
}
fn write_pipe(writer: &File, raw: &[u8]) -> Result<(), Code> {
    if raw.len() > 512 {
        return invalid();
    }
    if unsafe { libc::write(writer.as_raw_fd(), raw.as_ptr().cast(), raw.len()) }
        != raw.len() as isize
    {
        return Err(Code::Io);
    }
    Ok(())
}
fn notify_pipe(
    writer: &File,
    sent: &AtomicU8,
    lost: &AtomicU8,
    event: ExitEvent,
) -> Result<(), Code> {
    let index = match event {
        ExitEvent::OrdinaryQuit => 0,
        ExitEvent::Requested => 1,
        ExitEvent::Exited => 2,
    };
    let bit = 1 << index;
    if sent.fetch_or(bit, Ordering::AcqRel) & bit != 0 {
        return Ok(());
    }
    let mask = (lost.load(Ordering::Acquire) & 7) as usize;
    let result = write_pipe(writer, EXIT_MESSAGES[index][mask]);
    if result.is_err() {
        lost.fetch_or(bit, Ordering::AcqRel);
    }
    result
}
const EXIT_MESSAGES: [[&[u8; 2]; 8]; 3] = [
    [b"Q0", b"Q1", b"Q2", b"Q3", b"Q4", b"Q5", b"Q6", b"Q7"],
    [b"R0", b"R1", b"R2", b"R3", b"R4", b"R5", b"R6", b"R7"],
    [b"E0", b"E1", b"E2", b"E3", b"E4", b"E5", b"E6", b"E7"],
];
#[cfg(target_os = "macos")]
fn take_exit_writer(native: &Native) -> Result<Arc<File>, Code> {
    if native.exit_fd < 3 {
        return invalid();
    }
    let mut stat = std::mem::MaybeUninit::<libc::stat>::uninit();
    if unsafe { libc::fstat(native.exit_fd, stat.as_mut_ptr()) } != 0 {
        return invalid();
    }
    let stat = unsafe { stat.assume_init() };
    let flags = unsafe { libc::fcntl(native.exit_fd, libc::F_GETFL) };
    if stat.st_mode & libc::S_IFMT != libc::S_IFIFO
        || stat.st_uid != unsafe { libc::getuid() }
        || stat.st_dev as u64 != native.exit_device
        || stat.st_ino != native.exit_inode
        || flags < 0
        || flags & libc::O_ACCMODE != libc::O_WRONLY
        || flags & libc::O_NONBLOCK == 0
    {
        return invalid();
    }
    #[cfg(target_os = "macos")]
    if unsafe { libc::fcntl(native.exit_fd, libc::F_SETNOSIGPIPE, 1) } != 0 {
        return invalid();
    }
    let fd_flags = unsafe { libc::fcntl(native.exit_fd, libc::F_GETFD) };
    if fd_flags < 0
        || unsafe { libc::fcntl(native.exit_fd, libc::F_SETFD, fd_flags | libc::FD_CLOEXEC) } != 0
    {
        return invalid();
    }
    // Ownership transfers only after all checks. Retaining this exact object
    // prevents FD reuse; CLOEXEC excludes later manager/Core children.
    Ok(Arc::new(unsafe { File::from_raw_fd(native.exit_fd) }))
}
#[cfg(not(target_os = "macos"))]
fn take_exit_writer(_native: &Native) -> Result<Arc<File>, Code> {
    Err(Code::Unsupported)
}
#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct Parameters {
    schema_version: u32,
    nonce: String,
    writable_root: PathBuf,
    control_root: PathBuf,
    synthetic_shm: String,
    data_endpoint: String,
    control_endpoint: String,
    fake_endpoint: String,
}
#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct RuntimeManifest {
    schema_version: u32,
    build: crate::manager::Build,
    os: String,
    arch: String,
    min_system: String,
    manager_ipc: crate::manager::ManagerIpc,
    capabilities: Vec<String>,
    control_contract: crate::services::ControlContract,
    formats: crate::manager::coordination::FormatSet,
    auto_eligible: bool,
    pairing: Pairing,
}
#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct Pairing {
    source_build_id: String,
    evidence: String,
}
#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct PairEvidence {
    schema_version: u32,
    kind: String,
    test: bool,
    binding_sha256: String,
    source_build_id: String,
    target_binary_sha256: String,
    source_tree_sha256: String,
    seed_sha256: String,
    forward_readable: bool,
    backward_readable: bool,
}
impl Guard {
    /// Called before Builder/plugin/context effects. Env requests a context;
    /// only the strict owned marker, actual App and compiled bytes establish it.
    pub fn entry() -> Result<Option<Self>, Code> {
        let Some(root) = std::env::var_os("GUI_LIFECYCLE_ROOT") else {
            return if requested() { invalid() } else { Ok(None) };
        };
        let instance =
            std::env::var("GUI_LIFECYCLE_INSTANCE").map_err(|_| Code::SettingsInvalid)?;
        if !hex(&instance, 32) {
            return invalid();
        }
        let runtime = PathBuf::from(
            std::env::var_os("ROUTER_TEST_RUNTIME_ROOT").ok_or(Code::SettingsInvalid)?,
        );
        let marker = read(
            Path::new(&root),
            &runtime.join(".lifecycle-fixture.json"),
            8192,
        )?;
        let binding: Binding = decode(&marker)?;
        if binding.trial_root != Path::new(&root) {
            return invalid();
        }
        let native_raw = read(
            &binding.trial_root,
            &runtime.join("native-gui").join(format!("{instance}.json")),
            8192,
        )?;
        let native: Native = decode(&native_raw)?;
        if native.gui_instance != instance {
            return invalid();
        }
        let source: Source = decode(&read(
            &binding.trial_root,
            &native
                .app
                .join("Contents/Resources/lifecycle-fixture-build.json"),
            8192,
        )?)?;
        let mut guard = Self {
            binding,
            native,
            source,
            binding_hash: hash(&marker)?,
            native_hash: hash(&native_raw)?,
            mounted: Arc::new(AtomicBool::new(false)),
            injected: Arc::new(AtomicBool::new(false)),
            root_handle: Arc::new(open(Path::new(&root), Path::new(&root), true)?),
            started: std::time::Instant::now(),
            events: Arc::new(AtomicU64::new(0)),
            exit_writer: None,
            exit_notifications: Arc::new(AtomicU8::new(0)),
            exit_lost: Arc::new(AtomicU8::new(0)),
            coordinator: None,
            last_core: Arc::default(),
        };
        guard.revalidate()?;
        guard.environment()?;
        if option_env!("ROUTER_VERSION") != Some(guard.source.version.as_str())
            || option_env!("ROUTER_COMMIT") != Some(guard.source.source_commit.as_str())
            || option_env!("GUI_SOURCE_TREE_SHA256")
                != Some(guard.source.source_tree_sha256.as_str())
        {
            return invalid();
        }
        if std::env::current_exe().map_err(|_| Code::Io)? != guard.gui() {
            return invalid();
        }
        guard.binary(&guard.gui(), &guard.native.gui_sha256, false)?;
        guard.binary(&guard.router(), &guard.source.router_sha256, true)?;
        let mut router = open(guard.root(), &guard.router(), false)?;
        native_facts(&go_facts(&mut router)?, &guard.source)?;
        guard.coordinator = Some(Arc::new(coordinator::Channel::admit(&guard)?));
        containment::retain_compiled_stamp();
        guard.exit_writer = Some(take_exit_writer(&guard.native)?);
        let header = format!(
            "MRT12:{}:{}:{}\n",
            guard.binding.nonce, guard.native.gui_instance, guard.native.gui_sha256
        );
        guard.write_notification(header.as_bytes())?;
        EXIT_OBSERVER
            .set(ExitNotifier {
                writer: guard
                    .exit_writer
                    .as_ref()
                    .ok_or(Code::SettingsInvalid)?
                    .clone(),
                sent: guard.exit_notifications.clone(),
                lost: guard.exit_lost.clone(),
            })
            .map_err(|_| Code::SettingsInvalid)?;
        // Fixed transport-only checks precede Builder, settings, tokens,
        // control and every window. These are never ordinary GUI behavior.
        guard.containment_preflight()?;
        Ok(Some(guard))
    }
    pub fn root(&self) -> &Path {
        &self.binding.trial_root
    }
    pub fn home(&self) -> &Path {
        &self.binding.home
    }
    pub fn runtime(&self) -> &Path {
        &self.binding.runtime_root
    }
    pub fn app(&self) -> &Path {
        &self.native.app
    }
    pub fn gui(&self) -> PathBuf {
        self.app().join("Contents/MacOS/sluice-gui")
    }
    pub fn router_hash(&self) -> String {
        self.source.router_sha256.clone()
    }
    pub fn router(&self) -> PathBuf {
        self.app()
            .join("Contents/MacOS")
            .join(crate::paths::CORE_EXECUTABLE_NAME)
    }
    pub fn config_dir(&self) -> PathBuf {
        self.root().join("native")
    }
    pub fn log_dir(&self) -> PathBuf {
        self.config_dir().join("logs")
    }
    fn native_path(&self) -> PathBuf {
        self.runtime()
            .join("native-gui")
            .join(format!("{}.json", self.native.gui_instance))
    }
    pub fn entry_mode(&self) -> Entry {
        self.native.entry
    }
    fn root_matches(&self) -> Result<(), Code> {
        let retained = self.root_handle.metadata().map_err(|_| Code::Io)?;
        let entry = open(self.root(), self.root(), true)?
            .metadata()
            .map_err(|_| Code::Io)?;
        if (retained.dev(), retained.ino()) != (entry.dev(), entry.ino()) {
            return invalid();
        }
        Ok(())
    }
    pub fn revalidate(&self) -> Result<(), Code> {
        self.root_matches()?;
        self.source.validate(&self.binding_hash)?;
        if !hex(&self.binding.nonce, 32) || !hex(&self.native.gui_instance, 32) {
            return invalid();
        }
        if !hex(&self.native.child_policy_sha256, 64)
            || !hex(&self.native.child_policy_parameters_sha256, 64)
            || hash(&self.read(&self.runtime().join("native-child.sb"), LIMIT)?)?
                != self.native.child_policy_sha256
        {
            return invalid();
        }
        let parameters = self.read(&self.runtime().join("native-child-parameters.json"), 8192)?;
        if hash(&parameters)? != self.native.child_policy_parameters_sha256 {
            return invalid();
        }
        self.parent_controls()?;
        let parameters: Parameters = decode(&parameters)?;
        if parameters.schema_version != 1
            || parameters.nonce != self.binding.nonce
            || parameters.writable_root != self.root()
            || parameters.control_root
                != self
                    .root()
                    .parent()
                    .ok_or(Code::SettingsInvalid)?
                    .join("controls")
            || parameters.synthetic_shm != format!("/mrt12{}", &self.binding.nonce[..8])
        {
            return invalid();
        }
        for address in [
            &parameters.data_endpoint,
            &parameters.control_endpoint,
            &parameters.fake_endpoint,
        ] {
            crate::paths::loopback_addr(address)?;
        }
        if parameters.data_endpoint == parameters.control_endpoint
            || parameters.fake_endpoint == parameters.data_endpoint
            || parameters.fake_endpoint == parameters.control_endpoint
        {
            return invalid();
        }
        let b = &self.binding;
        let official = crate::paths::data_root(&b.home).join("runtime");
        let legacy_official = crate::paths::legacy_data_root(&b.home).join("runtime");
        if b.runtime_root.starts_with(&official)
            || official.starts_with(&b.runtime_root)
            || b.runtime_root.starts_with(&legacy_official)
            || legacy_official.starts_with(&b.runtime_root)
        {
            return invalid();
        }
        let n = &self.native;
        let s = &self.source;
        if b.schema_version != 1
            || !b.test
            || b.build_mode != MODE
            || !hex(&b.nonce, 32)
            || b.uid != unsafe { libc::getuid() }
            || n.schema_version != 1
            || n.kind != "native_lifecycle_fixture"
            || !n.test
            || n.build_mode != MODE
            || n.nonce != b.nonce
            || n.binding_sha256 != self.binding_hash
            || !b.home.starts_with(self.root())
            || b.home == *self.root()
            || !self.runtime().starts_with(self.home())
            || self.runtime() == self.home()
            || !self.app().starts_with(self.root())
            || self.app().extension().is_none_or(|e| e != "app")
            || !b.config_path.starts_with(self.root())
            || !b.state_dir.starts_with(self.root())
            || s.schema_version != 1
            || s.kind != "lifecycle_fixture_app"
            || !s.test
            || s.build_mode != MODE
            || s.binding_sha256 != self.binding_hash
            || !s.source_dirty
            || !hex(&s.source_commit, 40)
            || !hex(&s.source_tree_sha256, 64)
            || n.source_tree_sha256 != s.source_tree_sha256
            || n.gui_sha256 != s.gui_sha256
            || ![
                &s.router_sha256,
                &s.router_code_sha256,
                &s.gui_sha256,
                &s.contract_sha256,
            ]
            .iter()
            .all(|h| hex(h, 64))
        {
            return invalid();
        }
        for p in [
            self.root(),
            self.home(),
            self.runtime(),
            &b.state_dir,
            &self.config_dir(),
            &self.log_dir(),
            &self.root().join("opencode-config"),
            &self.root().join("tools"),
        ] {
            open(self.root(), p, true)?;
        }
        let meta = open(self.root(), self.runtime(), true)?
            .metadata()
            .map_err(|_| Code::Io)?;
        if (meta.dev(), meta.ino()) != (b.device, b.inode)
            || hash(&read(
                self.root(),
                &self.runtime().join(".lifecycle-fixture.json"),
                8192,
            )?)? != self.binding_hash
            || hash(&read(self.root(), &self.native_path(), 8192)?)? != self.native_hash
        {
            return invalid();
        }
        let config = self.read(&b.config_path, 1024 * 1024)?;
        let config: toml::Value =
            toml::from_str(std::str::from_utf8(&config).map_err(|_| Code::SettingsInvalid)?)
                .map_err(|_| Code::SettingsInvalid)?;
        let table = config.as_table().ok_or(Code::SettingsInvalid)?;
        if table.len() != 2
            || config
                .get("schema_version")
                .and_then(toml::Value::as_integer)
                != Some(4)
        {
            return invalid();
        }
        let server = config
            .get("server")
            .and_then(toml::Value::as_table)
            .ok_or(Code::SettingsInvalid)?;
        if server.len() != 2 {
            return invalid();
        }
        let data = server
            .get("data_addr")
            .and_then(toml::Value::as_str)
            .ok_or(Code::SettingsInvalid)?;
        let control = server
            .get("control_addr")
            .and_then(toml::Value::as_str)
            .ok_or(Code::SettingsInvalid)?;
        crate::paths::loopback_addr(data)?;
        crate::paths::loopback_addr(control)?;
        if data == control
            || data != parameters.data_endpoint
            || control != parameters.control_endpoint
        {
            return invalid();
        }
        if decode::<Source>(
            &self.read(
                &self
                    .app()
                    .join("Contents/Resources/lifecycle-fixture-build.json"),
                8192,
            )?,
        )? != self.source
        {
            return invalid();
        }
        if hash(
            &self.read(
                &self
                    .app()
                    .join("Contents/Resources/core-runtime-contract.json"),
                LIMIT,
            )?,
        )? != s.contract_sha256
        {
            return invalid();
        }
        Ok(())
    }
    fn parent_controls(&self) -> Result<containment::Parent, Code> {
        if !hex(&self.native.parent_controls_sha256, 64) {
            return invalid();
        }
        let raw = self.read(&self.runtime().join("native-parent-controls.json"), 8192)?;
        if hash(&raw)? != self.native.parent_controls_sha256 {
            return invalid();
        }
        let parent: containment::Parent = decode(&raw)?;
        let outer = self.root().parent().ok_or(Code::SettingsInvalid)?;
        let outer_meta = open(outer, outer, true)?.metadata().map_err(|_| Code::Io)?;
        let control_meta = open(outer, &outer.join("controls"), true)?
            .metadata()
            .map_err(|_| Code::Io)?;
        if parent.schema_version != 1
            || !parent.test
            || !parent.positive()
            || parent.nonce != self.binding.nonce
            || parent.outer_root != outer
            || parent.outer_device != outer_meta.dev()
            || parent.outer_inode != outer_meta.ino()
            || parent.control_device != control_meta.dev()
            || parent.control_inode != control_meta.ino()
            || parent.uid != unsafe { libc::getuid() }
            || parent.requested_policy_sha256 != self.native.child_policy_sha256
            || parent.requested_parameters_sha256 != self.native.child_policy_parameters_sha256
        {
            return invalid();
        }
        // shm identity is the parent's retained synthetic object, not a PID or
        // service-ownership assertion. Zero device values are valid on Darwin.
        let _ = (parent.shm_device, parent.shm_inode);
        Ok(parent)
    }
    fn containment_preflight(&self) -> Result<(), Code> {
        self.revalidate()?;
        let parent = self.parent_controls()?;
        let report = containment::run(
            &parent,
            self.root(),
            &parent.outer_root.join("controls"),
            &self.binding.nonce,
        )?;
        self.record(
            "containment_controls",
            serde_json::to_value(&report).map_err(|_| Code::Io)?,
        )?;
        if !report.pass {
            return invalid();
        }
        Ok(())
    }
    pub fn read(&self, path: &Path, limit: usize) -> Result<Vec<u8>, Code> {
        self.root_matches()?;
        let raw = read(self.root(), path, limit)?;
        self.root_matches()?;
        Ok(raw)
    }
    pub fn binary(&self, path: &Path, expected: &str, go: bool) -> Result<(), Code> {
        self.root_matches()?;
        let mut file = open(self.root(), path, false)?;
        let meta = file.metadata().map_err(|_| Code::Io)?;
        if meta.len() == 0
            || meta.len() > 256 * 1024 * 1024
            || meta.mode() & 0o111 == 0
            || sha256_reader(&mut file).map_err(|_| Code::Io)? != expected
        {
            return invalid();
        }
        if go {
            fixture_facts(&go_facts(&mut file)?, &self.source)?;
        }
        let entry = open(self.root(), path, false)?
            .metadata()
            .map_err(|_| Code::Io)?;
        if (
            meta.dev(),
            meta.ino(),
            meta.len(),
            meta.mtime(),
            meta.mtime_nsec(),
        ) != (
            entry.dev(),
            entry.ino(),
            entry.len(),
            entry.mtime(),
            entry.mtime_nsec(),
        ) {
            return invalid();
        }
        Ok(())
    }
    fn environment(&self) -> Result<(), Code> {
        let keys = self.path_env().into_keys().chain([
            "ROUTER_TEST_INSTANCE",
            "MODELROUTER_AUTOSTART_TEST",
            "PATH",
            "GUI_C4_TRIAL_ROOT",
            "GUI_C3_PROBE",
            "GUI_G0_PROBE",
            "GUI_G1_PROBE",
            "GUI_G2_PROBE",
            "DYLD_INSERT_LIBRARIES",
            "DYLD_LIBRARY_PATH",
        ]);
        let values = keys
            .filter_map(|k| std::env::var_os(k).map(|v| (k, v)))
            .collect();
        self.environment_values(&values)
    }
    fn environment_values(&self, values: &BTreeMap<&str, std::ffi::OsString>) -> Result<(), Code> {
        for (key, path) in self.path_env() {
            if values.get(key).map(|v| v.as_os_str()) != Some(path.as_os_str()) {
                return invalid();
            }
        }
        for key in ["ROUTER_TEST_INSTANCE", "MODELROUTER_AUTOSTART_TEST"] {
            if values.get(key).and_then(|v| v.to_str()) != Some("1") {
                return invalid();
            }
        }
        let allowed = format!(
            "{}:/usr/bin:/bin:/usr/sbin:/sbin",
            self.root().join("tools").display()
        );
        if values.get("PATH").and_then(|v| v.to_str()) != Some(allowed.as_str())
            || [
                "GUI_C4_TRIAL_ROOT",
                "GUI_C3_PROBE",
                "GUI_G0_PROBE",
                "GUI_G1_PROBE",
                "GUI_G2_PROBE",
                "DYLD_INSERT_LIBRARIES",
                "DYLD_LIBRARY_PATH",
            ]
            .iter()
            .any(|k| values.contains_key(k))
        {
            return invalid();
        }
        // No tool is needed at runtime. An empty private tool directory avoids
        // accidentally resolving a real user opencode via an entire user bin.
        if fs::read_dir(self.root().join("tools"))
            .map_err(|_| Code::Io)?
            .next()
            .is_some()
        {
            return invalid();
        }
        for p in self.path_env().into_values() {
            open(self.root(), &p, true)?;
        }
        Ok(())
    }
    fn path_env(&self) -> BTreeMap<&'static str, PathBuf> {
        BTreeMap::from([
            ("HOME", self.home().into()),
            ("ROUTER_TEST_RUNTIME_ROOT", self.runtime().into()),
            ("TMPDIR", self.root().join("tmp")),
            ("XDG_CONFIG_HOME", self.root().join("xdg/config")),
            ("XDG_DATA_HOME", self.root().join("xdg/data")),
            ("XDG_STATE_HOME", self.root().join("xdg/state")),
            ("XDG_CACHE_HOME", self.root().join("xdg/cache")),
            ("XDG_RUNTIME_DIR", self.root().join("xdg/runtime")),
            (
                "MODELROUTER_OPENCODE_CONFIG_DIR",
                self.root().join("opencode-config"),
            ),
        ])
    }
    pub fn command(&self, command: &mut Command) -> Result<(), Code> {
        self.revalidate()?;
        self.environment()?;
        self.apply_command(command);
        Ok(())
    }
    fn apply_command(&self, command: &mut Command) {
        command.env_clear();
        for (k, v) in self.path_env() {
            command.env(k, v);
        }
        command
            .env(
                "PATH",
                format!(
                    "{}:/usr/bin:/bin:/usr/sbin:/sbin",
                    self.root().join("tools").display()
                ),
            )
            .env("ROUTER_TEST_INSTANCE", "1");
    }
    fn execution_source(&self, path: &Path) -> Result<Source, Code> {
        if path == self.router() {
            return Ok(self.source.clone());
        }
        self.candidate_manifest(path)?;
        let raw = self.read(
            &path
                .parent()
                .ok_or(Code::SettingsInvalid)?
                .join("runtime-manifest.json"),
            LIMIT,
        )?;
        let object: serde_json::Value = decode(&raw)?;
        serde_json::from_value(object["source"].clone()).map_err(|_| Code::SettingsInvalid)
    }
    pub(crate) fn admit_fixed_creation(&self) -> Result<(), Code> {
        self.revalidate()?;
        self.coordinator.as_ref().ok_or(Code::Unsupported)?.fence()
    }
    pub(crate) fn spawn_fixture_manager(
        &self,
        mut command: Command,
        fixed: FixedStdio,
        operation: &str,
        revision: u64,
    ) -> Result<(), Code> {
        self.command(&mut command)?;
        let source = self.execution_source(Path::new(command.get_program()))?;
        let channel = self.coordinator.as_ref().ok_or(Code::Unsupported)?;
        let role = if operation.is_empty() {
            "manager"
        } else {
            "successor"
        };
        let child = channel.spawn(
            self,
            command,
            fixed,
            &source,
            coordinator::LaunchCorrelation {
                role,
                operation,
                revision,
            },
        )?;
        // Post-ACK remote exit reporting/cleanup is a later Stage3b increment.
        // The creator keeps this exact Child; no handle is transferred by JSON.
        channel.retain(child);
        Ok(())
    }
    fn with_selection_output<T>(
        &self,
        execute: impl FnOnce(PathBuf, File, std::fs::Metadata) -> Result<T, Code>,
    ) -> Result<T, Code> {
        self.root_matches()?;
        if !hex(&self.native.gui_instance, 32) {
            return invalid();
        }
        let ordinal = self
            .coordinator
            .as_ref()
            .ok_or(Code::Unsupported)?
            .selection_ordinal()?;
        let path = self.log_dir().join(format!(
            "selection-{}-{ordinal}.stdout",
            self.native.gui_instance
        ));
        use std::os::unix::fs::OpenOptionsExt;
        let output = fs::OpenOptions::new()
            .read(true)
            .write(true)
            .create_new(true)
            .mode(0o600)
            .custom_flags(libc::O_NOFOLLOW | libc::O_CLOEXEC)
            .open(&path)
            .map_err(|_| Code::Io)?;
        let original = output.metadata().map_err(|_| Code::Io)?;
        execute(path, output, original)
    }
    pub(crate) fn run_fixture_selection(
        &self,
        executable: &Path,
        args: &[String],
    ) -> Result<Vec<u8>, Code> {
        self.revalidate()?;
        let source = self.execution_source(executable)?;
        let channel = self.coordinator.as_ref().ok_or(Code::Unsupported)?;
        self.with_selection_output(|path, output, original| {
            let mut command = Command::new(executable);
            command.args(args);
            let mut fixed = FixedStdio::selection(output)?;
            fixed.configure(&mut command)?;
            self.command(&mut command)?;
            let mut created = channel.spawn(
                self,
                command,
                fixed,
                &source,
                coordinator::LaunchCorrelation {
                    role: "bootstrap_selection",
                    operation: "",
                    revision: 0,
                },
            )?;
            let deadline = std::time::Instant::now() + std::time::Duration::from_secs(2);
            let result = loop {
                match created.child_mut()?.try_wait() {
                    Ok(Some(status)) => {
                        break if status.success() {
                            Ok(())
                        } else {
                            Err(Code::Io)
                        }
                    }
                    Ok(None) if std::time::Instant::now() < deadline => {
                        std::thread::sleep(std::time::Duration::from_millis(5))
                    }
                    Ok(None) => break Err(Code::Timeout),
                    Err(_) => break Err(Code::Io),
                }
            };
            if let Err(error) = result {
                return channel.abort(error);
            }
            let entry = open(self.root(), &path, false)?
                .metadata()
                .map_err(|_| Code::Io)?;
            if (original.dev(), original.ino()) != (entry.dev(), entry.ino()) {
                return channel.abort(Code::SettingsInvalid);
            }
            let output = created.stdio_mut()?.output_mut();
            output.seek(SeekFrom::Start(0)).map_err(|_| Code::Io)?;
            let mut raw = Vec::new();
            output
                .take((LIMIT + 1) as u64)
                .read_to_end(&mut raw)
                .map_err(|_| Code::Io)?;
            if raw.is_empty() || raw.len() > LIMIT {
                return channel.abort(Code::TooLarge);
            }
            // This exact original Child was normally joined and its output
            // assessed. Its owned origin transients may now close separately.
            created.joined();
            Ok(raw)
        })
    }
    pub fn settings(&self, s: &Settings) -> Result<(), Code> {
        self.revalidate()?;
        if s.router_source != RouterSource::Bundled
            || s.auto_start_core
            || s.config_path.as_deref().map(Path::new) != Some(&self.binding.config_path)
            || s.state_dir.as_deref().map(Path::new) != Some(&self.binding.state_dir)
        {
            return invalid();
        }
        if !s.router_path.is_empty() {
            let p = Path::new(&s.router_path);
            if p == self.router() {
                self.binary(p, &self.source.router_sha256, true)?;
            } else {
                self.candidate_manifest(p)?;
            }
        }
        Ok(())
    }
    pub fn paths(&self, config: &Path, state: &Path) -> Result<(), Code> {
        self.revalidate()?;
        if config != self.binding.config_path || state != self.binding.state_dir {
            return invalid();
        }
        Ok(())
    }
    pub fn unwrap_manifest(&self, raw: &[u8], router: &Path) -> Result<serde_json::Value, Code> {
        #[derive(Deserialize)]
        #[serde(deny_unknown_fields)]
        struct Envelope {
            schema_version: u32,
            kind: String,
            test: bool,
            build_mode: String,
            source: Source,
            manifest: serde_json::Value,
        }
        self.revalidate()?;
        let e: Envelope = decode(raw)?;
        e.source.validate(&self.binding_hash)?;
        if e.schema_version != 1
            || e.kind != "lifecycle_fixture_runtime"
            || !e.test
            || e.build_mode != MODE
            || e.source.binding_sha256 != self.binding_hash
            || !e.source.test
            || e.source.build_mode != MODE
            || !e.source.source_dirty
            || !hex(&e.source.source_tree_sha256, 64)
        {
            return invalid();
        }
        self.binary_source(router, &e.source)?;
        let manifest: RuntimeManifest =
            serde_json::from_value(e.manifest.clone()).map_err(|_| Code::Protocol)?;
        manifest.build.validate()?;
        manifest.formats.validate()?;
        if manifest.schema_version != 1
            || manifest.os != "darwin"
            || manifest.arch != "arm64"
            || manifest.min_system != "26.0"
            || manifest.manager_ipc.major != 1
            || manifest.auto_eligible && !manifest.build.official()
            || manifest.control_contract.snapshot != "snapshot-v3-configured-v1"
            || manifest.control_contract.configuration != "configuration-v3-v1"
            || manifest.capabilities.is_empty()
            || manifest
                .capabilities
                .iter()
                .any(|c| !crate::manager::format_id(c))
            || manifest
                .capabilities
                .iter()
                .collect::<std::collections::BTreeSet<_>>()
                .len()
                != manifest.capabilities.len()
        {
            return invalid();
        }
        if manifest.pairing.source_build_id.is_empty() {
            if !manifest.pairing.evidence.is_empty() || !e.source.pairing_sha256.is_empty() {
                return invalid();
            }
        } else {
            if manifest.pairing.evidence != e.source.pairing_sha256
                || !hex(&manifest.pairing.evidence, 64)
            {
                return invalid();
            }
            let raw = self.read(
                &self
                    .runtime()
                    .join("fixture-pairing")
                    .join(format!("{}.json", manifest.pairing.evidence)),
                16384,
            )?;
            if hash(&raw)? != manifest.pairing.evidence {
                return invalid();
            }
            let pair: PairEvidence = decode(&raw)?;
            if pair.schema_version != 1
                || pair.kind != "lifecycle_fixture_pair"
                || !pair.test
                || pair.binding_sha256 != self.binding_hash
                || pair.source_build_id != manifest.pairing.source_build_id
                || pair.target_binary_sha256 != manifest.build.binary_sha256
                || pair.source_tree_sha256 != e.source.source_tree_sha256
                || !hex(&pair.seed_sha256, 64)
                || !pair.forward_readable
                || !pair.backward_readable
            {
                return invalid();
            }
        }
        let build: &serde_json::Value = &e.manifest["build"];
        if build["binary_sha256"] != e.source.router_sha256
            || build["commit"] != e.source.source_commit
            || build["version"] != e.source.version
            || build["code_sha256"] != e.source.router_code_sha256
        {
            return invalid();
        }
        Ok(e.manifest)
    }
    fn binary_source(&self, path: &Path, source: &Source) -> Result<(), Code> {
        self.root_matches()?;
        let mut file = open(self.root(), path, false)?;
        let before = file.metadata().map_err(|_| Code::Io)?;
        if before.len() == 0 || before.len() > 256 * 1024 * 1024 || before.mode() & 0o111 == 0 {
            return invalid();
        }
        if sha256_reader(&mut file).map_err(|_| Code::Io)? != source.router_sha256 {
            return invalid();
        }
        fixture_facts(&go_facts(&mut file)?, source)?;
        let after = open(self.root(), path, false)?
            .metadata()
            .map_err(|_| Code::Io)?;
        if (
            before.dev(),
            before.ino(),
            before.len(),
            before.mtime(),
            before.mtime_nsec(),
        ) != (
            after.dev(),
            after.ino(),
            after.len(),
            after.mtime(),
            after.mtime_nsec(),
        ) {
            return invalid();
        }
        self.root_matches()
    }
    pub fn candidate_manifest(&self, path: &Path) -> Result<serde_json::Value, Code> {
        let dir = path.parent().ok_or(Code::SettingsInvalid)?;
        if dir.parent() != Some(self.runtime().join("versions").as_path())
            || path
                .file_name()
                .and_then(|n| n.to_str())
                .is_none_or(|n| !crate::paths::is_core_executable_name(n))
        {
            return invalid();
        }
        self.unwrap_manifest(&self.read(&dir.join("runtime-manifest.json"), LIMIT)?, path)
    }
    pub fn registry(&self, raw: &[u8]) -> Result<Registry, Code> {
        self.revalidate()?;
        let r: Registry = decode(raw)?;
        let config_raw = self.read(&self.binding.config_path, 1024 * 1024)?;
        let config: toml::Value =
            toml::from_str(std::str::from_utf8(&config_raw).map_err(|_| Code::SettingsInvalid)?)
                .map_err(|_| Code::SettingsInvalid)?;
        let server = config.get("server").ok_or(Code::SettingsInvalid)?;
        if server.get("data_addr").and_then(toml::Value::as_str) != Some(r.data_addr.as_str())
            || server.get("control_addr").and_then(toml::Value::as_str)
                != Some(r.control_addr.as_str())
        {
            return invalid();
        }
        if !r.test
            || r.pid == 0
            || r.started_at == 0
            || r.state_dir != self.binding.state_dir
            || !hex(&r.commit, 40)
            || r.version.is_empty()
            || crate::paths::loopback_addr(&r.control_addr).is_err()
            || crate::paths::loopback_addr(&r.data_addr).is_err()
            || r.control_addr == r.data_addr
        {
            return invalid();
        }
        Ok(r)
    }
    pub fn registry_build(&self, r: &Registry, build: &crate::manager::Build) -> Result<(), Code> {
        if r.version != build.version || r.commit != build.commit {
            return invalid();
        }
        let path = crate::paths::core_executable_path(
            &self.runtime().join("versions").join(&build.build_id),
        )
        .map_err(|_| Code::Protocol)?;
        let manifest = self.candidate_manifest(&path)?;
        if serde_json::from_value::<crate::manager::Build>(manifest["build"].clone())
            .map_err(|_| Code::Protocol)?
            != *build
        {
            return invalid();
        }
        Ok(())
    }
    pub fn guard_config(&self, config: &tauri::Config) -> Result<(), Code> {
        if tauri::is_dev()
            || config.identifier != IDENTIFIER
            || config.app.windows.len() != 1
            || config.app.windows[0].label != "main"
            || config.app.windows[0].create
            || config.build.dev_url.is_some()
        {
            return invalid();
        }
        Ok(())
    }
    pub fn setup(&self, app: &tauri::App) -> Result<(), Code> {
        self.revalidate()?;
        self.environment()?;
        self.guard_config(app.config())?;
        #[cfg(target_os = "macos")]
        if objc2_foundation::NSBundle::mainBundle()
            .bundleIdentifier()
            .is_none_or(|id| id.to_string() != IDENTIFIER)
        {
            return invalid();
        }
        if !app.webview_windows().is_empty()
            || app.path().home_dir().map_err(|_| Code::Io)? != self.home()
            || app.path().app_config_dir().map_err(|_| Code::Io)? != self.config_dir()
            || app.path().app_log_dir().map_err(|_| Code::Io)? != self.log_dir()
        {
            return invalid();
        }
        for p in [
            app.path().app_data_dir(),
            app.path().app_local_data_dir(),
            app.path().app_cache_dir(),
        ] {
            let p = p.map_err(|_| Code::Io)?;
            open(self.root(), &p, true)?;
        }
        Ok(())
    }
    pub fn paths_receipt(&self, app: &tauri::App) -> Result<serde_json::Value, Code> {
        self.setup(app)?;
        #[cfg(target_os = "macos")]
        let foundation = {
            use objc2_foundation::{
                NSBundle, NSHomeDirectory, NSSearchPathDirectory as D, NSSearchPathDomainMask,
                NSSearchPathForDirectoriesInDomains, NSTemporaryDirectory,
            };
            if NSBundle::mainBundle()
                .bundleIdentifier()
                .is_none_or(|id| id.to_string() != IDENTIFIER)
            {
                return invalid();
            }
            let mut paths = serde_json::Map::new();
            for (key, dir) in [
                ("library", D::LibraryDirectory),
                ("application_support", D::ApplicationSupportDirectory),
                ("caches", D::CachesDirectory),
                ("autosave", D::AutosavedInformationDirectory),
            ] {
                let values = NSSearchPathForDirectoriesInDomains(
                    dir,
                    NSSearchPathDomainMask::UserDomainMask,
                    true,
                )
                .iter()
                .map(|s| s.to_string())
                .collect::<Vec<_>>();
                paths.insert(key.into(), serde_json::json!(values));
            }
            serde_json::json!({"home":NSHomeDirectory().to_string(),"temporary":NSTemporaryDirectory().to_string(),"directories":paths})
        };
        #[cfg(not(target_os = "macos"))]
        let foundation = serde_json::Value::Null;
        Ok(
            serde_json::json!({"windows":0,"settings":false,"control":false,"requested_incognito":true,"bundle_identifier":IDENTIFIER,"home":self.home(),"config":self.config_dir(),"log":self.log_dir(),"foundation_path_metadata":foundation,"containment":"NOT_VERIFIED_BY_PATH_METADATA"}),
        )
    }
    fn write_notification(&self, raw: &[u8]) -> Result<(), Code> {
        // POSIX PIPE_BUF >=512; the startup header and fixed callback bytes fit.
        write_pipe(self.exit_writer.as_ref().ok_or(Code::SettingsInvalid)?, raw)
    }
    #[cfg(test)]
    fn notify_exit(&self, event: ExitEvent) -> Result<(), Code> {
        notify_pipe(
            self.exit_writer.as_ref().ok_or(Code::SettingsInvalid)?,
            &self.exit_notifications,
            &self.exit_lost,
            event,
        )
    }
    pub fn record(&self, kind: &'static str, value: serde_json::Value) -> Result<(), Code> {
        self.revalidate()?;
        let sequence = self.events.fetch_add(1, Ordering::AcqRel);
        if sequence >= 32 {
            return invalid();
        }
        let wall_ms = u64::try_from(
            std::time::SystemTime::now()
                .duration_since(std::time::UNIX_EPOCH)
                .map_err(|_| Code::Io)?
                .as_millis(),
        )
        .map_err(|_| Code::Io)?;
        let directory = open(self.root(), self.runtime(), true)?;
        let name = c"native-events.jsonl";
        let fd = unsafe {
            libc::openat(
                directory.as_raw_fd(),
                name.as_ptr(),
                libc::O_WRONLY
                    | libc::O_APPEND
                    | libc::O_CREAT
                    | libc::O_NOFOLLOW
                    | libc::O_NONBLOCK
                    | libc::O_CLOEXEC,
                0o600,
            )
        };
        if fd < 0 {
            return invalid();
        }
        let mut out = unsafe { File::from_raw_fd(fd) };
        let m = out.metadata().map_err(|_| Code::Io)?;
        if !m.is_file()
            || m.uid() != unsafe { libc::getuid() }
            || m.mode() & 0o7777 != 0o600
            || m.nlink() != 1
            || m.len() > 1024 * 1024
        {
            return invalid();
        }
        use std::io::Write;
        let registry_path = self.runtime().join("test-instance.json");
        let registry = match fs::symlink_metadata(&registry_path) {
            Ok(_) => Some(self.registry(&self.read(&registry_path, 16384)?)?),
            Err(e) if e.kind() == std::io::ErrorKind::NotFound => None,
            Err(_) => return invalid(),
        };
        let raw=serde_json::to_vec(&serde_json::json!({"schema_version":1,"test":true,"build_mode":MODE,"nonce":self.binding.nonce,"gui_instance":self.native.gui_instance,"pid":std::process::id(),"sequence":sequence,"exit_observation_lost":self.exit_lost.load(Ordering::Acquire),"wall_ms":wall_ms,"monotonic_elapsed_ms":self.started.elapsed().as_millis(),"binding_sha256":self.binding_hash,"native_sha256":self.native_hash,"requested_child_policy_sha256":self.native.child_policy_sha256,"requested_child_policy_parameters_sha256":self.native.child_policy_parameters_sha256,"registry":registry,"registry_is_live_proof":false,"kind":kind,"value":value})).map_err(|_|Code::Io)?;
        if raw.len() > LIMIT {
            return invalid();
        }
        out.write_all(&raw)
            .and_then(|_| out.write_all(b"\n"))
            .and_then(|_| out.sync_all())
            .map_err(|_| Code::Io)?;
        self.root_matches()
    }
    fn claim_injection(&self, url: &tauri::Url) -> bool {
        let origin = if cfg!(target_os = "windows") {
            url.scheme() == "http" && url.host_str() == Some("tauri.localhost")
        } else {
            url.scheme() == "tauri" && url.host_str() == Some("localhost")
        };
        self.mounted()
            && origin
            && url.port().is_none()
            && url.username().is_empty()
            && url.password().is_none()
            && ["", "/"].contains(&url.path())
            && url.query().is_none()
            && url.fragment().is_none()
            && self
                .injected
                .compare_exchange(false, true, Ordering::AcqRel, Ordering::Acquire)
                .is_ok()
    }
    pub fn mounted(&self) -> bool {
        self.mounted.load(Ordering::Acquire)
    }
}
#[derive(Clone, Debug, Deserialize, Serialize, PartialEq, Eq)]
#[serde(deny_unknown_fields)]
pub struct Registry {
    pub pid: u32,
    pub started_at: u64,
    pub version: String,
    pub commit: String,
    pub control_addr: String,
    pub data_addr: String,
    pub state_dir: PathBuf,
    pub test: bool,
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
pub struct Action {
    kind: ActionKind,
}
#[derive(Deserialize)]
#[serde(rename_all = "snake_case")]
enum ActionKind {
    Mounted,
    Observed,
    Failed,
    Stopped,
    Changed,
    MenuStart,
    MenuStop,
    MenuRestart,
}
impl ActionKind {
    fn menu(&self) -> Option<(crate::g2_probe::Item, &'static str)> {
        use crate::g2_probe::Item;
        match self {
            Self::MenuStart => Some((Item::Start, "start")),
            Self::MenuStop => Some((Item::Stop, "stop")),
            Self::MenuRestart => Some((Item::Restart, "restart")),
            _ => None,
        }
    }
}
/// Press the real tray row; only the enabled native item reaches the App handler.
async fn menu_action(
    app: tauri::AppHandle,
    guard: Guard,
    item: crate::g2_probe::Item,
    name: &'static str,
) -> Result<(), Code> {
    guard.revalidate()?;
    tauri::async_runtime::spawn_blocking(move || crate::g2_probe::c8_menu(&app, item))
        .await
        .map_err(|_| Code::Io)?
        .map_err(|_| Code::TransactionBusy)?;
    guard.record("menu_action", serde_json::json!({"item":name}))
}
/// Durable manager facts behind a stop; registry and Core proof cannot exist yet.
async fn record_stopped(app: tauri::AppHandle, guard: Guard) -> Result<(), Code> {
    let snapshot = crate::manager::manager_status(app).await?;
    let status = snapshot
        .status
        .as_ref()
        .ok_or(Code::CoreIdentityUnverified)?;
    if !snapshot.connected
        || status.core.running()
        || status.core.identity.is_some()
        || status.manual_stop.is_some()
    {
        return Err(Code::CoreIdentityUnverified);
    }
    guard.record("core_stopped", serde_json::json!({"snapshot":snapshot}))
}
#[tauri::command]
pub async fn lifecycle_probe(app: tauri::AppHandle, action: Action) -> Result<(), Code> {
    let guard = app
        .try_state::<Guard>()
        .ok_or(Code::SettingsInvalid)?
        .inner()
        .clone();
    if !guard.mounted() {
        return invalid();
    }
    if matches!(action.kind, ActionKind::Failed) {
        return guard.record("renderer_failed", serde_json::json!({"native_proof":null}));
    }
    if !matches!(action.kind, ActionKind::Mounted | ActionKind::Observed)
        && guard.entry_mode() != Entry::CoreControls
    {
        return invalid();
    }
    if let Some((item, name)) = action.kind.menu() {
        return menu_action(app, guard, item, name).await;
    }
    if matches!(action.kind, ActionKind::Stopped) {
        return record_stopped(app, guard).await;
    }
    let kind = match action.kind {
        ActionKind::Mounted => "renderer_mounted",
        _ => "renderer_observed",
    };
    // Once a Core exists, every observation binds the actual strict registry.
    let raw = guard.read(&guard.runtime().join("test-instance.json"), 16384)?;
    let registry = guard.registry(&raw)?;
    // Reuse the real bounded native HTTP lifecycle proof, not a renderer label
    // or registry version alone. Its inner wire/status remains unchanged.
    let snapshot = crate::manager::manager_status(app.clone()).await?;
    if !snapshot.connected
        || !snapshot.core.connected
        || snapshot.native_seam.compatibility.is_none()
    {
        return Err(Code::CoreIdentityUnverified);
    }
    let status = snapshot
        .status
        .as_ref()
        .ok_or(Code::CoreIdentityUnverified)?;
    let identity = status
        .core
        .identity
        .as_ref()
        .ok_or(Code::CoreIdentityUnverified)?;
    let build = status
        .core
        .build
        .as_ref()
        .ok_or(Code::CoreIdentityUnverified)?;
    if registry.pid != identity.pid || registry.started_at != identity.started_at as u64 {
        return invalid();
    }
    guard.registry_build(&registry, build)?;
    if guard.read(&guard.runtime().join("test-instance.json"), 16384)? != raw {
        return invalid();
    }
    let current = (identity.pid, identity.started_at as u64);
    let mut last = guard.last_core.lock().map_err(|_| Code::Io)?;
    // A retried observation must wait for the replacement, not re-prove its predecessor.
    if matches!(action.kind, ActionKind::Changed) && *last == Some(current) {
        return Err(Code::CoreIdentityUnverified);
    }
    guard.record(
        kind,
        serde_json::json!({"registry_identity":identity,"core_build":build,"snapshot":snapshot}),
    )?;
    *last = Some(current);
    Ok(())
}

/// First page is inert. No existing WK configuration is passed; Wry must create
/// its nonPersistentDataStore. The actual readback precedes compiled App mount.
pub fn create_window(app: &tauri::AppHandle, guard: &Guard) -> Result<(), Code> {
    guard.revalidate()?;
    let window = tauri::WebviewWindowBuilder::new(
        app,
        "main",
        tauri::WebviewUrl::External("about:blank".parse().map_err(|_| Code::Io)?),
    )
    .incognito(true)
    .visible(false)
    .title("Sluice lifecycle fixture")
    .inner_size(1000.0, 700.0)
    .build()
    .map_err(|_| Code::Io)?;
    let next = window.clone();
    let guard = guard.clone();
    window.with_webview(move|native|{
        #[cfg(target_os="macos")]
        let safe=unsafe{
            let webview=&*(native.inner() as *const objc2_web_kit::WKWebView);
            let window=&*(native.ns_window() as *const objc2_app_kit::NSWindow);
            window.setRestorable(false);window.disableSnapshotRestoration();
            !webview.configuration().websiteDataStore().isPersistent()&&!window.isRestorable()&&window.frameAutosaveName().is_empty()
        };
        #[cfg(not(target_os="macos"))] let safe=false;
        if !safe || guard.record("native_store",serde_json::json!({"persistent":false,"restorable":false,"frame_autosave":false})).is_err(){app_exit(&next);return;}
        if crate::setup_lifecycle_business(next.app_handle(),&guard).is_err(){app_exit(&next);return;}
        guard.mounted.store(true,Ordering::Release);
        let url=if cfg!(target_os="windows"){"http://tauri.localhost"}else{"tauri://localhost"};
        // On the main thread this closure runs while the dispatcher holds the
        // window ID lock navigate also takes, so navigation has to leave it.
        std::thread::spawn(move||if next.navigate(url.parse().expect("fixed app URL")).and_then(|_|next.show()).is_err(){app_exit(&next);});
    }).map_err(|_|Code::Io)
}
fn app_exit(window: &tauri::WebviewWindow) {
    window.app_handle().exit(1);
}
pub fn inject(window: &tauri::WebviewWindow) {
    if let Some(guard) = window.try_state::<Guard>() {
        if window.url().is_ok_and(|url| guard.claim_injection(&url)) {
            let script = format!(
                "({})({})",
                include_str!("../../src/dev/lifecycle-probe.js"),
                serde_json::to_string(&guard.entry_mode()).expect("closed entry")
            );
            if window.eval(&script).is_err() {
                window.app_handle().exit(1);
            }
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::os::unix::fs::{symlink, PermissionsExt};
    struct Harness {
        _outer: tempfile::TempDir,
        guard: Guard,
    }
    fn harness() -> Harness {
        let outer = tempfile::tempdir().unwrap();
        fs::set_permissions(outer.path(), fs::Permissions::from_mode(0o700)).unwrap();
        let root = outer.path().join("trial");
        let home = root.join("home");
        let runtime = home.join("runtime");
        let state = root.join("state");
        let app = root.join("应用 调试.app");
        for path in [
            &runtime,
            &state,
            &root.join("native/logs"),
            &root.join("native/caches"),
            &root.join("opencode-config"),
            &root.join("tools"),
            &root.join("tmp"),
            &root.join("xdg/config"),
            &root.join("xdg/data"),
            &root.join("xdg/state"),
            &root.join("xdg/cache"),
            &root.join("xdg/runtime"),
            &app.join("Contents/MacOS"),
            &app.join("Contents/Resources"),
        ] {
            fs::create_dir_all(path).unwrap();
        }
        fn private_tree(p: &Path) {
            fs::set_permissions(p, fs::Permissions::from_mode(0o700)).unwrap();
            for e in fs::read_dir(p).unwrap() {
                let e = e.unwrap();
                if e.file_type().unwrap().is_dir() {
                    private_tree(&e.path());
                }
            }
        }
        private_tree(&root);
        let meta = fs::metadata(&runtime).unwrap();
        let binding = Binding {
            schema_version: 1,
            test: true,
            build_mode: MODE.into(),
            nonce: "a".repeat(32),
            trial_root: root.clone(),
            home,
            runtime_root: runtime.clone(),
            config_path: root.join("config.toml"),
            state_dir: state,
            device: meta.dev(),
            inode: meta.ino(),
            uid: unsafe { libc::getuid() },
        };
        file(&root,"config.toml",b"schema_version=4\n[server]\ndata_addr='127.0.0.1:29001'\ncontrol_addr='127.0.0.1:29002'\n");
        let marker = serde_json::to_vec(&binding).unwrap();
        file(&runtime, ".lifecycle-fixture.json", &marker);
        let mut source = source();
        source.binding_sha256 = hash(&marker).unwrap();
        let router = macho(&facts(&source));
        source.router_sha256 = hash(&router).unwrap();
        source.gui_sha256 = hash(b"synthetic native GUI input").unwrap();
        source.contract_sha256 = hash(b"{}").unwrap();
        file(
            &app.join("Contents/MacOS"),
            crate::paths::CORE_EXECUTABLE_NAME,
            &router,
        );
        file(
            &app.join("Contents/MacOS"),
            "sluice-gui",
            b"synthetic native GUI input",
        );
        for name in [crate::paths::CORE_EXECUTABLE_NAME, "sluice-gui"] {
            fs::set_permissions(
                app.join("Contents/MacOS").join(name),
                fs::Permissions::from_mode(0o700),
            )
            .unwrap();
        }
        file(
            &app.join("Contents/Resources"),
            "lifecycle-fixture-build.json",
            &serde_json::to_vec(&source).unwrap(),
        );
        file(
            &app.join("Contents/Resources"),
            "core-runtime-contract.json",
            b"{}",
        );
        let policy = b"(version 1)\n(deny default)\n";
        file(&runtime, "native-child.sb", policy);
        let parameters=serde_json::to_vec(&serde_json::json!({"schema_version":1,"nonce":binding.nonce,"writable_root":root,"control_root":root.parent().unwrap().join("controls"),"synthetic_shm":format!("/mrt12{}",&binding.nonce[..8]),"data_endpoint":"127.0.0.1:29001","control_endpoint":"127.0.0.1:29002","fake_endpoint":"127.0.0.1:29003"})).unwrap();
        file(&runtime, "native-child-parameters.json", &parameters);
        let controls = outer.path().join("controls");
        fs::create_dir(&controls).unwrap();
        fs::set_permissions(&controls, fs::Permissions::from_mode(0o700)).unwrap();
        let om = fs::metadata(outer.path()).unwrap();
        let cm = fs::metadata(&controls).unwrap();
        let parent=serde_json::to_vec(&serde_json::json!({"schema_version":1,"test":true,"nonce":binding.nonce,"outer_root":outer.path(),"outer_device":om.dev(),"outer_inode":om.ino(),"control_device":cm.dev(),"control_inode":cm.ino(),"uid":om.uid(),"shm_device":0,"shm_inode":0,"bootstrap":[0,0,0],"shm":0,"outside":0,"inside":0,"requested_policy_sha256":hash(policy).unwrap(),"requested_parameters_sha256":hash(&parameters).unwrap()})).unwrap();
        file(&runtime, "native-parent-controls.json", &parent);
        let native = Native {
            schema_version: 1,
            kind: "native_lifecycle_fixture".into(),
            test: true,
            build_mode: MODE.into(),
            binding_sha256: source.binding_sha256.clone(),
            nonce: binding.nonce.clone(),
            app,
            gui_sha256: source.gui_sha256.clone(),
            source_tree_sha256: source.source_tree_sha256.clone(),
            child_policy_sha256: hash(policy).unwrap(),
            child_policy_parameters_sha256: hash(&parameters).unwrap(),
            parent_controls_sha256: hash(&parent).unwrap(),
            gui_instance: "a".repeat(32),
            exit_fd: 0,
            exit_device: 0,
            exit_inode: 0,
            entry: Entry::Observe,
        };
        let native_raw = serde_json::to_vec(&native).unwrap();
        let native_dir = runtime.join("native-gui");
        fs::create_dir(&native_dir).unwrap();
        fs::set_permissions(&native_dir, fs::Permissions::from_mode(0o700)).unwrap();
        file(
            &native_dir,
            &format!("{}.json", native.gui_instance),
            &native_raw,
        );
        let guard = Guard {
            binding,
            native,
            source,
            binding_hash: hash(&marker).unwrap(),
            native_hash: hash(&native_raw).unwrap(),
            mounted: Arc::new(AtomicBool::new(false)),
            injected: Arc::new(AtomicBool::new(false)),
            root_handle: Arc::new(open(&root, &root, true).unwrap()),
            started: std::time::Instant::now(),
            events: Arc::new(AtomicU64::new(0)),
            exit_writer: None,
            exit_notifications: Arc::new(AtomicU8::new(0)),
            exit_lost: Arc::new(AtomicU8::new(0)),
            coordinator: None,
            last_core: Arc::default(),
        };
        Harness {
            _outer: outer,
            guard,
        }
    }
    fn selection_guard_for_output_test(base: &Guard, instance: &str, slot: u64) -> Guard {
        let mut guard = base.clone();
        guard.native.gui_instance = instance.into();
        guard.events = Arc::new(AtomicU64::new(0));
        let raw = serde_json::to_vec(&guard.native).unwrap();
        guard.native_hash = hash(&raw).unwrap();
        fs::write(guard.native_path(), &raw).unwrap();
        fs::set_permissions(guard.native_path(), fs::Permissions::from_mode(0o600)).unwrap();
        guard.coordinator = Some(Arc::new(coordinator::Channel::selection_test_channel(
            &guard.source,
            instance,
            slot,
            |_| panic!("output allocation must precede injected spawn"),
        )));
        assert_eq!(guard.revalidate(), Ok(()));
        guard
    }
    #[test]
    fn increment2_fix1_selection_outputs_are_per_gui_and_same_invocation_cannot_replace() {
        use std::io::Write;
        let h = harness();
        let a = selection_guard_for_output_test(&h.guard, &"1".repeat(32), 1);
        let b = selection_guard_for_output_test(&h.guard, &"2".repeat(32), 2);
        assert_eq!(
            a.events.load(Ordering::Acquire),
            b.events.load(Ordering::Acquire)
        );
        let effects = AtomicU64::new(0);
        let first = a
            .with_selection_output(|path, mut file, _| {
                file.write_all(b"retained original").unwrap();
                effects.fetch_add(1, Ordering::AcqRel);
                Ok(path)
            })
            .unwrap();
        let second = b
            .with_selection_output(|path, _, meta| {
                assert_eq!(meta.mode() & 0o777, 0o600);
                effects.fetch_add(1, Ordering::AcqRel);
                Ok(path)
            })
            .unwrap();
        assert_ne!(first, second);
        let repeated = a.with_selection_output(|_, _, _| {
            effects.fetch_add(1, Ordering::AcqRel);
            Ok(())
        });
        assert!(repeated.is_err());
        assert_eq!(effects.load(Ordering::Acquire), 2);
        assert_eq!(fs::read(first).unwrap(), b"retained original");
    }
    #[test]
    fn owned_context_accepts_only_fixed_paths_and_strict_test_registry() {
        let h = harness();
        let g = &h.guard;
        assert_eq!(g.revalidate(), Ok(()));
        assert_eq!(g.binary(&g.router(), &g.router_hash(), true), Ok(()));
        let settings = Settings {
            router_source: RouterSource::Bundled,
            router_path: String::new(),
            config_path: Some(g.binding.config_path.to_string_lossy().into_owned()),
            state_dir: Some(g.binding.state_dir.to_string_lossy().into_owned()),
            auto_start_core: false,
        };
        assert_eq!(g.settings(&settings), Ok(()));
        let mut bad = settings.clone();
        bad.auto_start_core = true;
        assert!(g.settings(&bad).is_err());
        let mut bad = settings.clone();
        bad.state_dir = Some("/outside".into());
        assert!(g.settings(&bad).is_err());
        let registry = serde_json::json!({"pid":123,"started_at":456,"version":g.source.version,"commit":g.source.source_commit,"control_addr":"127.0.0.1:29002","data_addr":"127.0.0.1:29001","state_dir":g.binding.state_dir,"test":true});
        assert!(g.registry(&serde_json::to_vec(&registry).unwrap()).is_ok());
        for (key, value) in [
            ("test", serde_json::json!(false)),
            ("pid", serde_json::json!(0)),
            ("started_at", serde_json::json!(0)),
            ("state_dir", serde_json::json!("/outside")),
            ("mode", serde_json::json!(MODE)),
        ] {
            let mut bad = registry.clone();
            bad[key] = value;
            assert!(
                g.registry(&serde_json::to_vec(&bad).unwrap()).is_err(),
                "{key}"
            );
        }
        let mut bad = registry;
        bad.as_object_mut().unwrap().remove("test");
        assert!(g.registry(&serde_json::to_vec(&bad).unwrap()).is_err());
        let marker = g.runtime().join(".lifecycle-fixture.json");
        let mut b = g.binding.clone();
        b.nonce = "b".repeat(32);
        fs::write(&marker, serde_json::to_vec(&b).unwrap()).unwrap();
        assert!(g.revalidate().is_err());
    }
    #[test]
    fn retained_root_rejects_replacement_even_when_new_directory_is_private() {
        let h = harness();
        let g = &h.guard;
        assert_eq!(g.revalidate(), Ok(()));
        let old = g.root().with_file_name("retained");
        fs::rename(g.root(), &old).unwrap();
        fs::create_dir(g.root()).unwrap();
        fs::set_permissions(g.root(), fs::Permissions::from_mode(0o700)).unwrap();
        assert!(g.revalidate().is_err());
    }
    #[test]
    fn fixture_identifier_cannot_fall_back_when_context_is_missing() {
        assert!(guard_identifier(IDENTIFIER, false).is_err());
        assert_eq!(guard_identifier(IDENTIFIER, true), Ok(()));
        assert_eq!(guard_identifier("local.modelrouter.gui", false), Ok(()));
        assert!(guard_identifier("local.modelrouter.gui", true).is_err());
    }
    #[test]
    #[ignore = "requires separately compiled private Go artifacts; static reads only"]
    fn actual_compiled_artifacts_match_native_mode_reader() {
        let root =
            PathBuf::from(std::env::var_os("MODE_ARTIFACTS").expect("private artifact root"));
        let mut source = source();
        source.version = "0.0.0-stage2-source".into();
        source.source_commit = "14fc552b57b9e454cecc1a4ed8d90c431629fc60".into();
        source.source_tree_sha256 =
            std::env::var("STAGE2_SOURCE_SHA256").expect("frozen compiler input digest");
        let tag = root.join("router-fixture-stage2");
        let normal = root.join("router-production-stage2");
        let tagged = go_facts(&mut File::open(&tag).unwrap()).expect("actual Go Mach-O section");
        assert_eq!(fixture_facts(&tagged, &source), Ok(()));
        let production =
            go_facts(&mut File::open(&normal).unwrap()).expect("actual normal Go Mach-O section");
        assert!(fixture_facts(&production, &source).is_err());
        println!(
            "actual static Go fixture={} normal={}",
            sha256_reader(File::open(tag).unwrap()).unwrap(),
            sha256_reader(File::open(normal).unwrap()).unwrap()
        );
    }
    #[test]
    fn automatic_overrides_and_child_environment_have_no_user_tool_fallback() {
        let h = harness();
        let g = &h.guard;
        let mut values = g
            .path_env()
            .into_iter()
            .map(|(k, v)| (k, v.into_os_string()))
            .collect::<BTreeMap<_, _>>();
        values.insert("ROUTER_TEST_INSTANCE", "1".into());
        values.insert("MODELROUTER_AUTOSTART_TEST", "1".into());
        values.insert(
            "PATH",
            format!(
                "{}:/usr/bin:/bin:/usr/sbin:/sbin",
                g.root().join("tools").display()
            )
            .into(),
        );
        assert_eq!(g.environment_values(&values), Ok(()));
        for key in [
            "MODELROUTER_AUTOSTART_TEST",
            "MODELROUTER_OPENCODE_CONFIG_DIR",
            "XDG_DATA_HOME",
        ] {
            let mut bad = values.clone();
            bad.remove(key);
            assert!(g.environment_values(&bad).is_err());
        }
        for (key, value) in [
            ("PATH", "/Users/example/.bun/bin:/usr/bin"),
            ("MODELROUTER_OPENCODE_CONFIG_DIR", "/outside"),
            ("DYLD_INSERT_LIBRARIES", "/outside"),
        ] {
            let mut bad = values.clone();
            bad.insert(key, value.into());
            assert!(g.environment_values(&bad).is_err());
        }
        let mut command = Command::new(g.router());
        command.env("PARENT_ONLY", "synthetic");
        g.apply_command(&mut command);
        let env = command
            .get_envs()
            .map(|(k, v)| {
                (
                    k.to_string_lossy().into_owned(),
                    v.map(|v| v.to_string_lossy().into_owned()),
                )
            })
            .collect::<BTreeMap<_, _>>();
        assert!(!env.contains_key("PARENT_ONLY"));
        assert_eq!(env["HOME"].as_deref(), g.home().to_str());
        assert_eq!(
            env["ROUTER_TEST_RUNTIME_ROOT"].as_deref(),
            g.runtime().to_str()
        );
        assert_eq!(env["ROUTER_TEST_INSTANCE"].as_deref(), Some("1"));
        file(&g.root().join("tools"), "opencode", b"never executed");
        assert!(g.environment_values(&values).is_err());
    }
    #[test]
    fn cached_envelope_keeps_full_source_mode_and_unchanged_manifest() {
        let h = harness();
        let g = &h.guard;
        let build = crate::manager::Build {
            version: g.source.version.clone(),
            commit: g.source.source_commit.clone(),
            binary_sha256: g.source.router_sha256.clone(),
            code_sha256: g.source.router_code_sha256.clone(),
            build_id: format!("{}-{}", g.source.source_commit, g.source.router_sha256),
        };
        let dir = g.runtime().join("versions").join(&build.build_id);
        fs::create_dir_all(&dir).unwrap();
        fs::set_permissions(dir.parent().unwrap(), fs::Permissions::from_mode(0o700)).unwrap();
        fs::set_permissions(&dir, fs::Permissions::from_mode(0o700)).unwrap();
        let path = dir.join(crate::paths::CORE_EXECUTABLE_NAME);
        fs::copy(g.router(), &path).unwrap();
        fs::set_permissions(&path, fs::Permissions::from_mode(0o500)).unwrap();
        let inner = serde_json::json!({"schema_version":1,"build":build,"os":"darwin","arch":"arm64","min_system":"26.0","manager_ipc":{"major":1,"minor":0},"capabilities":["idle_stop"],"control_contract":{"snapshot":"snapshot-v3-configured-v1","configuration":"configuration-v3-v1"},"formats":crate::manager::bootstrap::candidate_formats(),"auto_eligible":true,"pairing":{"source_build_id":"","evidence":""}});
        let envelope = serde_json::json!({"schema_version":1,"kind":"lifecycle_fixture_runtime","test":true,"build_mode":MODE,"source":g.source,"manifest":inner});
        let raw = serde_json::to_vec(&envelope).unwrap();
        file(&dir, "runtime-manifest.json", &raw);
        assert_eq!(g.candidate_manifest(&path).unwrap(), inner);
        assert!(g
            .unwrap_manifest(&serde_json::to_vec(&inner).unwrap(), &path)
            .is_err());
        for changed in ["test", "build_mode", "source", "manifest"] {
            let mut bad = envelope.clone();
            match changed {
                "test" => bad[changed] = serde_json::json!(false),
                "build_mode" => bad[changed] = serde_json::json!("production"),
                "source" => bad[changed]["binding_sha256"] = serde_json::json!("0".repeat(64)),
                _ => bad[changed]["unexpected"] = serde_json::json!(true),
            };
            assert!(g
                .unwrap_manifest(&serde_json::to_vec(&bad).unwrap(), &path)
                .is_err());
        }
    }
    #[cfg(target_os = "macos")]
    fn exit_pipe(guard: &mut Guard) -> File {
        use std::os::fd::IntoRawFd;
        let mut fds = [-1; 2];
        assert_eq!(unsafe { libc::pipe(fds.as_mut_ptr()) }, 0);
        let reader = unsafe { File::from_raw_fd(fds[0]) };
        let writer = unsafe { File::from_raw_fd(fds[1]) };
        for file in [&reader, &writer] {
            let flags = unsafe { libc::fcntl(file.as_raw_fd(), libc::F_GETFL) };
            assert!(flags >= 0);
            assert_eq!(
                unsafe { libc::fcntl(file.as_raw_fd(), libc::F_SETFL, flags | libc::O_NONBLOCK) },
                0
            );
        }
        let meta = writer.metadata().unwrap();
        let mut native = guard.native.clone();
        native.exit_fd = writer.as_raw_fd();
        native.exit_device = meta.dev();
        native.exit_inode = meta.ino();
        let raw = writer.into_raw_fd();
        assert_eq!(raw, native.exit_fd);
        guard.exit_writer = Some(take_exit_writer(&native).unwrap());
        reader
    }
    #[test]
    #[cfg(target_os = "macos")]
    fn exit_notifications_use_pinned_nonblocking_cloexec_pipe_without_root_io() {
        let mut h = harness();
        let mut reader = exit_pipe(&mut h.guard);
        let writer = h.guard.exit_writer.as_ref().unwrap();
        assert_ne!(
            unsafe { libc::fcntl(writer.as_raw_fd(), libc::F_GETFD) } & libc::FD_CLOEXEC,
            0
        );
        assert_eq!(
            unsafe { libc::fcntl(writer.as_raw_fd(), libc::F_GETNOSIGPIPE) },
            1
        );
        assert_eq!(h.guard.notify_exit(ExitEvent::OrdinaryQuit), Ok(()));
        let mut raw = [0; 2];
        reader.read_exact(&mut raw).unwrap();
        assert_eq!(&raw, b"Q0");
        assert_eq!(h.guard.notify_exit(ExitEvent::OrdinaryQuit), Ok(()));
        assert_eq!(
            reader.read(&mut raw).unwrap_err().kind(),
            std::io::ErrorKind::WouldBlock
        );
        fs::rename(h.guard.root(), h.guard.root().with_file_name("retained")).unwrap();
        assert_eq!(h.guard.notify_exit(ExitEvent::Requested), Ok(()));
        reader.read_exact(&mut raw).unwrap();
        assert_eq!(&raw, b"R0");
    }
    #[test]
    #[cfg(target_os = "macos")]
    fn full_exit_pipe_records_loss_without_blocking_waiting_or_retry() {
        let mut h = harness();
        let mut reader = exit_pipe(&mut h.guard);
        let fd = h.guard.exit_writer.as_ref().unwrap().as_raw_fd();
        for raw in [&[0u8; 512][..], &[0u8; 1][..]] {
            loop {
                let n = unsafe { libc::write(fd, raw.as_ptr().cast(), raw.len()) };
                if n < 0 {
                    assert_eq!(
                        std::io::Error::last_os_error().kind(),
                        std::io::ErrorKind::WouldBlock
                    );
                    break;
                }
                assert_eq!(n, raw.len() as isize);
            }
        }
        assert_eq!(h.guard.notify_exit(ExitEvent::OrdinaryQuit), Err(Code::Io));
        assert_eq!(h.guard.exit_lost.load(Ordering::Acquire), 1);
        let mut raw = [0; 4096];
        loop {
            match reader.read(&mut raw) {
                Ok(n) => assert!(n > 0),
                Err(e) => {
                    assert_eq!(e.kind(), std::io::ErrorKind::WouldBlock);
                    break;
                }
            }
        }
        assert_eq!(h.guard.notify_exit(ExitEvent::Requested), Ok(()));
        let mut event = [0; 2];
        reader.read_exact(&mut event).unwrap();
        assert_eq!(
            &event, b"R1",
            "surviving notification explicitly reports prior loss"
        );
    }
    #[test]
    #[cfg(target_os = "macos")]
    fn closed_exit_pipe_does_not_panic_or_sigpipe_terminate() {
        let mut h = harness();
        let reader = exit_pipe(&mut h.guard);
        drop(reader);
        assert_eq!(h.guard.notify_exit(ExitEvent::Exited), Err(Code::Io));
        assert_eq!(h.guard.exit_lost.load(Ordering::Acquire), 4);
    }
    #[test]
    fn compiled_app_probe_is_one_shot_and_never_injected_into_blank_or_foreign_pages() {
        let h = harness();
        let g = &h.guard;
        let url: tauri::Url = "tauri://localhost/".parse().unwrap();
        assert!(!g.claim_injection(&url));
        g.mounted.store(true, Ordering::Release);
        for foreign in [
            "about:blank",
            "https://example.invalid/",
            "tauri://foreign/",
            "tauri://localhost/?redirect=foreign",
        ] {
            assert!(!g.claim_injection(&foreign.parse().unwrap()));
        }
        assert!(g.claim_injection(&url));
        assert!(!g.claim_injection(&url));
    }
    pub(super) fn source() -> Source {
        Source {
            schema_version: 1,
            kind: "lifecycle_fixture_app".into(),
            test: true,
            build_mode: MODE.into(),
            binding_sha256: "b".repeat(64),
            version: "0.0.0-fixture".into(),
            source_commit: "a".repeat(40),
            source_tree_sha256: "c".repeat(64),
            source_dirty: true,
            build_stamp: "pure-unit".into(),
            router_sha256: "d".repeat(64),
            router_code_sha256: "e".repeat(64),
            gui_sha256: "f".repeat(64),
            contract_sha256: "0".repeat(64),
            pairing_sha256: String::new(),
        }
    }
    fn facts(source: &Source) -> BTreeMap<String, String> {
        BTreeMap::from([
        ("path".into(),"sluice/cmd/sluice".into()),("-tags".into(),MODE.into()),("vcs.revision".into(),source.source_commit.clone()),("vcs.modified".into(),"true".into()),
        ("-ldflags".into(),format!("-X sluice/internal/app.Version={} -X=sluice/internal/app.Commit={} -X sluice/internal/coreruntime.fixtureSourceSHA256={}",source.version,source.source_commit,source.source_tree_sha256))])
    }
    #[test]
    fn increment2_native_fact_admission_refuses_unsupported_before_launch() {
        let s = source();
        let mut f = facts(&s);
        assert_eq!(fixture_facts(&f, &s), Ok(()));
        assert!(native_facts(&f, &s).is_err());
        f.insert("CGO_ENABLED".into(), "0".into());
        assert_eq!(fixture_facts(&f, &s), Ok(()));
        assert!(native_facts(&f, &s).is_err());
        f.insert("CGO_ENABLED".into(), "1".into());
        assert_eq!(native_facts(&f, &s), Ok(()));
    }
    #[test]
    fn increment2_native_launch_has_zero_prearm_or_spawn_when_unsupported() {
        let s = source();
        let mut effects = 0;
        for cgo in [None, Some("0")] {
            let mut f = facts(&s);
            if let Some(cgo) = cgo {
                f.insert("CGO_ENABLED".into(), cgo.into());
            }
            assert!(native_launch(&f, &s, || {
                effects += 1;
                Ok(())
            })
            .is_err());
        }
        assert_eq!(effects, 0);
        let mut f = facts(&s);
        f.insert("CGO_ENABLED".into(), "1".into());
        assert_eq!(
            native_launch(&f, &s, || {
                effects += 1;
                Ok(())
            }),
            Ok(())
        );
        assert_eq!(effects, 1);
    }
    #[test]
    fn fixture_compiler_facts_require_exact_unique_assignments() {
        let s = source();
        let valid = facts(&s);
        assert_eq!(fixture_facts(&valid, &s), Ok(()));
        let mut quoted = valid.clone();
        quoted.insert(
            "-ldflags".into(),
            serde_json::to_string(&valid["-ldflags"]).unwrap(),
        );
        assert_eq!(fixture_facts(&quoted, &s), Ok(()));
        for flags in [
            format!("{}suffix", valid["-ldflags"]),
            format!(
                "{} -X sluice/internal/app.Version={}",
                valid["-ldflags"], s.version
            ),
            valid["-ldflags"].replace(&s.version, "wrong"),
            valid["-ldflags"].replace(&s.source_commit, "wrong"),
            format!("{} -X", valid["-ldflags"]),
            format!("-Z text{}", valid["-ldflags"]),
            format!("-extldflags='text {} end'", valid["-ldflags"]),
        ] {
            let mut f = valid.clone();
            f.insert("-ldflags".into(), flags);
            assert!(fixture_facts(&f, &s).is_err());
        }
        for (key, value) in [
            ("-tags", "lifecyclefixture_extra"),
            ("vcs.modified", "false"),
            ("vcs.revision", "wrong"),
            ("path", "arbitrary/script"),
        ] {
            let mut f = valid.clone();
            f.insert(key.into(), value.into());
            assert!(fixture_facts(&f, &s).is_err());
        }
    }
    fn varint(mut n: usize, out: &mut Vec<u8>) {
        while n >= 128 {
            out.push((n as u8 & 127) | 128);
            n >>= 7;
        }
        out.push(n as u8);
    }
    fn macho(f: &BTreeMap<String, String>) -> Vec<u8> {
        let mut module = vec![0xff; 16];
        module.extend_from_slice(format!("path\t{}\n", f["path"]).as_bytes());
        for (k, v) in f {
            if k != "path" {
                module.extend_from_slice(format!("build\t{k}={v}\n").as_bytes());
            }
        }
        module.extend([0xff; 16]);
        let mut info = b"\xff Go buildinf:".to_vec();
        info.extend([8, 2]);
        info.resize(32, 0);
        varint(9, &mut info);
        info.extend_from_slice(b"go1.27.1x");
        varint(module.len(), &mut info);
        info.extend(module);
        let mut raw = vec![0u8; 184];
        raw[0..4].copy_from_slice(&0xfeedfacfu32.to_le_bytes());
        raw[4..8].copy_from_slice(&0x0100000cu32.to_le_bytes());
        raw[16..20].copy_from_slice(&1u32.to_le_bytes());
        raw[20..24].copy_from_slice(&152u32.to_le_bytes());
        raw[32..36].copy_from_slice(&0x19u32.to_le_bytes());
        raw[36..40].copy_from_slice(&152u32.to_le_bytes());
        raw[96..100].copy_from_slice(&1u32.to_le_bytes());
        raw[104..120].copy_from_slice(b"__go_buildinfo\0\0");
        raw[144..152].copy_from_slice(&(info.len() as u64).to_le_bytes());
        raw[152..156].copy_from_slice(&184u32.to_le_bytes());
        raw.extend(info);
        raw
    }
    fn file(root: &Path, name: &str, raw: &[u8]) -> PathBuf {
        let p = root.join(name);
        fs::write(&p, raw).unwrap();
        fs::set_permissions(&p, fs::Permissions::from_mode(0o600)).unwrap();
        p
    }
    #[test]
    fn bounded_macho_reader_requires_real_section_and_inline_framing() {
        let root = tempfile::tempdir().unwrap();
        let valid = facts(&source());
        let bytes = macho(&valid);
        let p = file(root.path(), "router", &bytes);
        assert_eq!(go_facts(&mut File::open(&p).unwrap()).unwrap(), valid);
        for changed in [
            b"#!/bin/sh\necho lifecyclefixture".to_vec(),
            bytes[..80].to_vec(),
            {
                let mut b = bytes.clone();
                b[199] = 0;
                b
            },
            {
                let mut b = bytes.clone();
                b[144..152].copy_from_slice(&100000u64.to_le_bytes());
                b
            },
        ] {
            fs::write(&p, changed).unwrap();
            assert!(go_facts(&mut File::open(&p).unwrap()).is_err());
        }
    }
    #[test]
    fn private_reader_rejects_alias_hardlink_mode_and_capacity() {
        let root = tempfile::tempdir().unwrap();
        fs::set_permissions(root.path(), fs::Permissions::from_mode(0o700)).unwrap();
        let p = file(root.path(), "value", b"safe");
        assert_eq!(read(root.path(), &p, 4).unwrap(), b"safe");
        assert!(read(root.path(), &p, 3).is_err());
        let link = root.path().join("link");
        symlink(&p, &link).unwrap();
        assert!(read(root.path(), &link, 4).is_err());
        fs::remove_file(link).unwrap();
        fs::hard_link(&p, root.path().join("hard")).unwrap();
        assert!(read(root.path(), &p, 4).is_err());
        fs::remove_file(root.path().join("hard")).unwrap();
        fs::set_permissions(&p, fs::Permissions::from_mode(0o644)).unwrap();
        assert!(read(root.path(), &p, 4).is_err());
    }
    #[test]
    fn native_schema_is_distinct_and_closed() {
        let n = Native {
            schema_version: 1,
            kind: "native_lifecycle_fixture".into(),
            test: true,
            build_mode: MODE.into(),
            binding_sha256: "a".repeat(64),
            nonce: "a".repeat(32),
            app: "/synthetic/App.app".into(),
            gui_sha256: "b".repeat(64),
            source_tree_sha256: "c".repeat(64),
            child_policy_sha256: "d".repeat(64),
            child_policy_parameters_sha256: "e".repeat(64),
            parent_controls_sha256: "f".repeat(64),
            gui_instance: "a".repeat(32),
            exit_fd: 0,
            exit_device: 0,
            exit_inode: 0,
            entry: Entry::PathsOnly,
        };
        let raw = serde_json::to_value(n).unwrap();
        assert!(decode::<Native>(&serde_json::to_vec(&raw).unwrap()).is_ok());
        for key in ["test", "nonce", "entry", "parent_controls_sha256"] {
            let mut bad = raw.clone();
            bad.as_object_mut().unwrap().remove(key);
            assert!(decode::<Native>(&serde_json::to_vec(&bad).unwrap()).is_err());
        }
        let mut bad = raw;
        bad["arbitrary_path"] = serde_json::json!("/outside");
        assert!(decode::<Native>(&serde_json::to_vec(&bad).unwrap()).is_err());
        assert!(decode::<Action>(br#"{"kind":"exec","pid":1}"#).is_err());
        assert!(decode::<Action>(br#"{"kind":"observed","path":"/outside"}"#).is_err());
    }
}
