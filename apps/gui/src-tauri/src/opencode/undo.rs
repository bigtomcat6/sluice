use super::document::{self, FieldChange, Format, Node};
use super::{cname, config_format, json_name, open_at, reject_acl, Directory, Stamp, LIMIT};
use crate::error::Code;
use crate::settings::SettingsStore;
use serde::{Deserialize, Serialize};
use serde_json::Value;
use std::{
    ffi::OsStr,
    fs::{self, File},
    io::{Read, Write},
    os::{
        fd::AsRawFd,
        unix::fs::{MetadataExt, PermissionsExt},
    },
    path::{Path, PathBuf},
    time::{SystemTime, UNIX_EPOCH},
};

#[cfg(test)]
use std::cell::RefCell;

const VERSION: u32 = 1;
const MAX_JOURNAL: usize = 16 * 1024 * 1024;
const MAX_FIELDS: usize = 1024;

#[derive(Clone, Copy, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub(super) struct DirectoryIdentity {
    pub(super) dev: u64,
    pub(super) ino: u64,
}

#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub(super) struct StoredStamp {
    dev: u64,
    pub(super) ino: u64,
    mode: u32,
    modified_secs: u64,
    modified_nanos: u32,
}

impl StoredStamp {
    pub(super) fn from_stamp(stamp: &Stamp) -> Result<Self, Code> {
        let modified = stamp
            .modified
            .duration_since(UNIX_EPOCH)
            .map_err(|_| Code::Io)?;
        Ok(Self {
            dev: stamp.dev,
            ino: stamp.ino,
            mode: stamp.mode,
            modified_secs: modified.as_secs(),
            modified_nanos: modified.subsec_nanos(),
        })
    }
}

#[derive(Clone, Copy, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub(super) enum JournalState {
    Prepared,
    Completed,
    Reconciled,
}

#[derive(Clone, Debug, PartialEq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub(super) struct UndoField {
    pub(super) path: Vec<String>,
    pub(super) before: Option<Value>,
    pub(super) after: Option<Value>,
}

// A plugin-array edit this journal owns exactly. `after` is true when the
// write made `entry` present and false when it removed it, so undoing the undo
// can restore the same entry without guessing from array drift.
#[derive(Clone, Debug, PartialEq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub(super) struct OwnedPluginChange {
    pub(super) entry: Value,
    pub(super) after: bool,
}

#[derive(Clone, Debug, PartialEq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub(super) struct UndoRecord {
    pub(super) version: u32,
    pub(super) id: String,
    pub(super) state: JournalState,
    pub(super) target_path: PathBuf,
    pub(super) directory_identity: DirectoryIdentity,
    pub(super) original_stamp: Option<StoredStamp>,
    pub(super) last_published_stamp: Option<StoredStamp>,
    pub(super) original_bytes: Option<Vec<u8>>,
    pub(super) next_bytes: Vec<u8>,
    pub(super) fields: Vec<UndoField>,
    // Optional so journals written before the managed plugin metadata existed
    // remain readable; those journals never touch the plugin array.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub(super) owned_plugin: Option<OwnedPluginChange>,
}

fn numeric_id(value: &str) -> Result<u64, Code> {
    if value.is_empty() || value.len() > 20 || value.starts_with('0') {
        return Err(Code::OpencodeRecoveryRequired);
    }
    let id = value
        .parse::<u64>()
        .map_err(|_| Code::OpencodeRecoveryRequired)?;
    if id == 0 || id.to_string() != value {
        return Err(Code::OpencodeRecoveryRequired);
    }
    Ok(id)
}

fn validate_record(record: &UndoRecord) -> Result<(), Code> {
    if record.version != VERSION
        || numeric_id(&record.id).is_err()
        || record.next_bytes.is_empty()
        || record.next_bytes.len() > LIMIT
        || record
            .original_bytes
            .as_ref()
            .is_some_and(|bytes| bytes.len() > LIMIT)
        || (record.fields.is_empty() && record.owned_plugin.is_none())
        || record.fields.len() > MAX_FIELDS
        || record.fields.iter().any(|field| {
            field
                .path
                .first()
                .is_some_and(|key| key.as_str() == "plugins")
        })
        || record
            .owned_plugin
            .as_ref()
            .is_some_and(|change| !change.entry.is_object())
        || (record.state == JournalState::Completed && record.last_published_stamp.is_none())
        || (record.state == JournalState::Prepared && record.last_published_stamp.is_some())
        || (record.state == JournalState::Reconciled && record.last_published_stamp.is_some())
    {
        return Err(Code::OpencodeRecoveryRequired);
    }
    json_name(&record.target_path)?;
    let paths = &record.target_path;
    if paths.components().any(|part| {
        matches!(
            part,
            std::path::Component::ParentDir | std::path::Component::CurDir
        )
    }) {
        return Err(Code::OpencodeRecoveryRequired);
    }
    if record.directory_identity.dev == 0 && record.directory_identity.ino == 0 {
        return Err(Code::OpencodeRecoveryRequired);
    }
    for (index, field) in record.fields.iter().enumerate() {
        if field.path.is_empty()
            || field.path.len() > 64
            || field
                .path
                .iter()
                .any(|key| key.is_empty() || key.len() > 256)
            || field.before == field.after
        {
            return Err(Code::OpencodeRecoveryRequired);
        }
        for other in &record.fields[index + 1..] {
            if field.path == other.path {
                return Err(Code::OpencodeRecoveryRequired);
            }
        }
    }
    Ok(())
}

fn serialize(record: &UndoRecord) -> Result<Vec<u8>, Code> {
    validate_record(record).map_err(|_| Code::OpencodeRecoveryRequired)?;
    let raw = serde_json::to_vec(record).map_err(|_| Code::OpencodeRecoveryRequired)?;
    if raw.len() > MAX_JOURNAL {
        return Err(Code::OpencodeRecoveryRequired);
    }
    Ok(raw)
}

fn record_root(store: &SettingsStore) -> PathBuf {
    store.app_config_dir().join("opencode-undo")
}

pub(super) struct Journal {
    root: File,
    identity: DirectoryIdentity,
}

impl Journal {
    pub(super) fn bind(store: &SettingsStore, create: bool) -> Result<Option<Self>, Code> {
        let path = record_root(store);
        let mut directory = Directory::open(&path)?;
        if !directory.missing.is_empty() {
            if !create {
                return Ok(None);
            }
            directory = directory.create()?;
        }
        if let Some(parent) = path.parent() {
            let parent = Directory::open(parent)?;
            if !parent.missing.is_empty() {
                return Err(Code::OpencodeRecoveryRequired);
            }
            reject_acl(&parent.file)?;
            if create {
                parent
                    .file
                    .sync_all()
                    .map_err(|_| Code::OpencodeRecoveryRequired)?;
            }
        }
        let metadata = directory
            .file
            .metadata()
            .map_err(|_| Code::OpencodeRecoveryRequired)?;
        if !metadata.is_dir()
            || metadata.uid() != unsafe { libc::getuid() }
            || metadata.mode() & 0o7777 != 0o700
        {
            return Err(Code::OpencodeRecoveryRequired);
        }
        reject_acl(&directory.file)?;
        Ok(Some(Self {
            identity: DirectoryIdentity {
                dev: metadata.dev(),
                ino: metadata.ino(),
            },
            root: directory.file,
        }))
    }

    pub(super) fn prepare(self, record: &UndoRecord) -> Result<PreparedJournal, Code> {
        let root = &self.root;
        let mut candidate = next_id();
        for _ in 0..32 {
            let id = candidate.to_string();
            let name = format!("{id}.json");
            let mut record = record.clone();
            record.version = VERSION;
            record.id = id.clone();
            record.state = JournalState::Prepared;
            record.last_published_stamp = None;
            let raw = serialize(&record)?;
            let temp = format!(
                ".{id}.{}.tmp",
                SystemTime::now()
                    .duration_since(UNIX_EPOCH)
                    .map_err(|_| Code::OpencodeRecoveryRequired)?
                    .as_nanos()
            );
            let mut file = match open_at(
                root,
                OsStr::new(&temp),
                libc::O_WRONLY | libc::O_CREAT | libc::O_EXCL,
                0o600,
            ) {
                Ok(file) => file,
                Err(error) if error.kind() == std::io::ErrorKind::AlreadyExists => {
                    candidate = candidate
                        .checked_add(1)
                        .ok_or(Code::OpencodeRecoveryRequired)?;
                    continue;
                }
                Err(_) => return Err(Code::OpencodeRecoveryRequired),
            };
            let mut linked = false;
            let write: Result<(), Code> = (|| {
                file.set_permissions(fs::Permissions::from_mode(0o600))
                    .map_err(|_| Code::OpencodeRecoveryRequired)?;
                reject_acl(&file)?;
                fault("prepare_before_write")?;
                file.write_all(&raw)
                    .map_err(|_| Code::OpencodeRecoveryRequired)?;
                fault("prepare_after_write")?;
                file.sync_all()
                    .map_err(|_| Code::OpencodeRecoveryRequired)?;
                fault("prepare_after_file_sync")?;
                let temp_name = cname(OsStr::new(&temp))?;
                let target = cname(OsStr::new(&name))?;
                let result = unsafe {
                    libc::linkat(
                        root.as_raw_fd(),
                        temp_name.as_ptr(),
                        root.as_raw_fd(),
                        target.as_ptr(),
                        0,
                    )
                };
                if result != 0 {
                    let error = std::io::Error::last_os_error();
                    return if error.kind() == std::io::ErrorKind::AlreadyExists {
                        Err(Code::OpencodeConflict)
                    } else {
                        Err(Code::OpencodeRecoveryRequired)
                    };
                }
                linked = true;
                fsync_root(root)?;
                fault("prepare_after_dir_sync")?;
                Ok(())
            })();
            let temp_name = cname(OsStr::new(&temp))?;
            unsafe {
                libc::unlinkat(root.as_raw_fd(), temp_name.as_ptr(), 0);
            }
            if write.is_ok() {
                return Ok(PreparedJournal { journal: self, id });
            }
            if linked {
                let final_name = cname(OsStr::new(&name))?;
                unsafe {
                    libc::unlinkat(root.as_raw_fd(), final_name.as_ptr(), 0);
                }
            }
            if write == Err(Code::OpencodeConflict) {
                candidate = candidate
                    .checked_add(1)
                    .ok_or(Code::OpencodeRecoveryRequired)?;
                continue;
            }
            return Err(Code::OpencodeRecoveryRequired);
        }
        Err(Code::OpencodeRecoveryRequired)
    }

    pub(super) fn verify_reachable(&self, store: &SettingsStore) -> Result<(), Code> {
        let Some(reachable) = Self::bind(store, false)? else {
            return Err(Code::OpencodeRecoveryRequired);
        };
        let bound = self
            .root
            .metadata()
            .map_err(|_| Code::OpencodeRecoveryRequired)?;
        if reachable.identity != self.identity
            || bound.dev() != self.identity.dev
            || bound.ino() != self.identity.ino
        {
            return Err(Code::OpencodeRecoveryRequired);
        }
        Ok(())
    }

    pub(super) fn complete(&self, id: &str, published: &Stamp) -> Result<(), Code> {
        let mut record = open_record(&self.root, id)?;
        if record.state == JournalState::Completed {
            return Ok(());
        }
        if record.state != JournalState::Prepared {
            return Err(Code::OpencodeRecoveryRequired);
        }
        record.state = JournalState::Completed;
        record.last_published_stamp = Some(StoredStamp::from_stamp(published)?);
        replace_record(&self.root, &record)
    }
}

pub(super) struct PreparedJournal {
    journal: Journal,
    id: String,
}

impl PreparedJournal {
    pub(super) fn id(&self) -> &str {
        &self.id
    }

    pub(super) fn verify_reachable(&self, store: &SettingsStore) -> Result<(), Code> {
        self.journal.verify_reachable(store)
    }

    pub(super) fn complete(&self, published: &Stamp) -> Result<(), Code> {
        self.journal.complete(&self.id, published)
    }

    pub(super) fn abandon_unpublished(&self) -> Result<(), Code> {
        let mut record = open_record(&self.journal.root, &self.id)?;
        if record.state != JournalState::Prepared {
            return Err(Code::OpencodeRecoveryRequired);
        }
        record.state = JournalState::Reconciled;
        replace_record(&self.journal.root, &record)
    }
}

fn fsync_root(root: &File) -> Result<(), Code> {
    root.sync_all().map_err(|_| Code::OpencodeRecoveryRequired)
}

fn open_record(root: &File, id: &str) -> Result<UndoRecord, Code> {
    numeric_id(id)?;
    let name = format!("{id}.json");
    let file = open_at(root, OsStr::new(&name), libc::O_RDONLY, 0)
        .map_err(|_| Code::OpencodeRecoveryRequired)?;
    let metadata = file
        .metadata()
        .map_err(|_| Code::OpencodeRecoveryRequired)?;
    if !metadata.is_file()
        || metadata.uid() != unsafe { libc::getuid() }
        || metadata.mode() & 0o7777 != 0o600
    {
        return Err(Code::OpencodeRecoveryRequired);
    }
    reject_acl(&file)?;
    let mut raw = Vec::new();
    file.take((MAX_JOURNAL + 1) as u64)
        .read_to_end(&mut raw)
        .map_err(|_| Code::OpencodeRecoveryRequired)?;
    if raw.is_empty() || raw.len() > MAX_JOURNAL {
        return Err(Code::OpencodeRecoveryRequired);
    }
    let record: UndoRecord =
        serde_json::from_slice(&raw).map_err(|_| Code::OpencodeRecoveryRequired)?;
    validate_record(&record).map_err(|_| Code::OpencodeRecoveryRequired)?;
    if record.id != id {
        return Err(Code::OpencodeRecoveryRequired);
    }
    Ok(record)
}

fn errno_location() -> *mut libc::c_int {
    #[cfg(target_os = "macos")]
    unsafe {
        libc::__error()
    }
    #[cfg(not(target_os = "macos"))]
    unsafe {
        libc::__errno_location()
    }
}

fn set_errno(value: libc::c_int) {
    unsafe {
        *errno_location() = value;
    }
}

fn get_errno() -> libc::c_int {
    unsafe { *errno_location() }
}

fn entry_result(
    entry: *mut libc::dirent,
    errno: libc::c_int,
) -> Result<Option<std::ffi::OsString>, Code> {
    use std::os::unix::ffi::OsStrExt;
    if entry.is_null() {
        return if errno == 0 {
            Ok(None)
        } else {
            Err(Code::OpencodeRecoveryRequired)
        };
    }
    let name = unsafe { std::ffi::CStr::from_ptr((*entry).d_name.as_ptr()) }.to_bytes();
    Ok(Some(OsStr::from_bytes(name).to_owned()))
}

fn read_directory_entry(directory: *mut libc::DIR) -> Result<Option<std::ffi::OsString>, Code> {
    set_errno(0);
    let entry = unsafe { libc::readdir(directory) };
    entry_result(entry, get_errno())
}

struct DirectoryStream(*mut libc::DIR);

impl Drop for DirectoryStream {
    fn drop(&mut self) {
        if !self.0.is_null() {
            unsafe {
                libc::closedir(self.0);
            }
        }
    }
}

fn root_names(root: &File) -> Result<Vec<std::ffi::OsString>, Code> {
    let listing = open_at(root, OsStr::new("."), libc::O_RDONLY | libc::O_DIRECTORY, 0)
        .map_err(|_| Code::OpencodeRecoveryRequired)?;
    let directory = unsafe { libc::fdopendir(listing.as_raw_fd()) };
    if directory.is_null() {
        return Err(Code::OpencodeRecoveryRequired);
    }
    std::mem::forget(listing);
    let directory = DirectoryStream(directory);
    let mut names = Vec::new();
    loop {
        let Some(name) = read_directory_entry(directory.0)? else {
            break;
        };
        if name != OsStr::new(".") && name != OsStr::new("..") {
            names.push(name);
            fault("journal_readdir_after_entry")?;
        }
    }
    Ok(names)
}

fn records(root: &File) -> Result<Vec<UndoRecord>, Code> {
    let mut ids = Vec::new();
    for name in root_names(root)? {
        let Some(name) = name.to_str() else {
            continue;
        };
        let Some(id) = name.strip_suffix(".json") else {
            continue;
        };
        let id = numeric_id(id)?;
        ids.push((id, id.to_string()));
    }
    ids.sort_unstable_by_key(|(id, _)| *id);
    let mut result = Vec::with_capacity(ids.len());
    for (_, id) in ids {
        result.push(open_record(root, &id)?);
    }
    Ok(result)
}

fn current_is(current: Option<&[u8]>, expected: &Option<Vec<u8>>) -> bool {
    match (current, expected) {
        (None, None) => true,
        (Some(left), Some(right)) => left == right,
        _ => false,
    }
}

#[cfg(test)]
#[derive(Default)]
struct Faults(RefCell<Vec<&'static str>>);

#[cfg(test)]
thread_local! {
    static FAULTS: Faults = Faults::default();
}

#[cfg(test)]
pub(super) fn arm_fault(point: &'static str) {
    FAULTS.with(|faults| faults.0.borrow_mut().push(point));
}

pub(super) fn fault(point: &'static str) -> Result<(), Code> {
    #[cfg(test)]
    {
        let hit = FAULTS.with(|faults| {
            let mut faults = faults.0.borrow_mut();
            if let Some(index) = faults.iter().position(|armed| *armed == point) {
                faults.remove(index);
                true
            } else {
                false
            }
        });
        if hit {
            return Err(Code::OpencodeRecoveryRequired);
        }
    }
    let _ = point;
    Ok(())
}

fn next_id() -> u64 {
    let now = SystemTime::now()
        .duration_since(UNIX_EPOCH)
        .unwrap_or_default()
        .as_nanos()
        .min(u128::from(u64::MAX)) as u64;
    now.max(1)
}

#[cfg(test)]
pub(super) fn prepare_journal(
    store: &SettingsStore,
    record: &UndoRecord,
) -> Result<PreparedJournal, Code> {
    Journal::bind(store, true)?
        .ok_or(Code::OpencodeRecoveryRequired)?
        .prepare(record)
}

fn replace_record(root: &File, record: &UndoRecord) -> Result<(), Code> {
    let raw = serialize(record)?;
    let name = format!("{}.json", record.id);
    let temp = format!(
        ".{}.{}.tmp",
        record.id,
        SystemTime::now()
            .duration_since(UNIX_EPOCH)
            .map_err(|_| Code::OpencodeRecoveryRequired)?
            .as_nanos()
    );
    let result = (|| {
        let mut file = open_at(
            root,
            OsStr::new(&temp),
            libc::O_WRONLY | libc::O_CREAT | libc::O_EXCL,
            0o600,
        )
        .map_err(|_| Code::OpencodeRecoveryRequired)?;
        file.set_permissions(fs::Permissions::from_mode(0o600))
            .map_err(|_| Code::OpencodeRecoveryRequired)?;
        reject_acl(&file)?;
        file.write_all(&raw)
            .map_err(|_| Code::OpencodeRecoveryRequired)?;
        file.sync_all()
            .map_err(|_| Code::OpencodeRecoveryRequired)?;
        fault("complete_before_rename")?;
        let temp_name = cname(OsStr::new(&temp))?;
        let target = cname(OsStr::new(&name))?;
        let renamed = unsafe {
            libc::renameat(
                root.as_raw_fd(),
                temp_name.as_ptr(),
                root.as_raw_fd(),
                target.as_ptr(),
            )
        } == 0;
        if !renamed {
            return Err(Code::OpencodeRecoveryRequired);
        }
        fsync_root(root)?;
        fault("complete_after_dir_sync")?;
        Ok(())
    })();
    let temp_name = cname(OsStr::new(&temp))?;
    unsafe {
        libc::unlinkat(root.as_raw_fd(), temp_name.as_ptr(), 0);
    }
    result
}

pub(super) fn reconcile(
    store: &SettingsStore,
    target: &Path,
    directory: &DirectoryIdentity,
    current: Option<&[u8]>,
    stamp: Option<&Stamp>,
) -> Result<Option<String>, Code> {
    let Some(root) = Journal::bind(store, false)? else {
        return Ok(None);
    };
    let mut changed = false;
    let mut all = records(&root.root)?;
    for record in &mut all {
        if record.target_path != target
            || record.directory_identity != *directory
            || record.state != JournalState::Prepared
        {
            continue;
        }
        if current_is(current, &Some(record.next_bytes.clone())) {
            let stamp = stamp.ok_or(Code::OpencodeRecoveryRequired)?;
            record.state = JournalState::Completed;
            record.last_published_stamp = Some(StoredStamp::from_stamp(stamp)?);
            replace_record(&root.root, record)?;
            changed = true;
        } else if current_is(current, &record.original_bytes) {
            record.state = JournalState::Reconciled;
            replace_record(&root.root, record)?;
            changed = true;
        } else {
            return Err(Code::OpencodeRecoveryRequired);
        }
    }
    if changed {
        // Re-read after atomic replacement so the returned id is from durable
        // content, not the pre-update in-memory copy.
        all = records(&root.root)?;
    }
    let latest = all
        .iter()
        .filter(|record| {
            record.target_path == target
                && record.directory_identity == *directory
                && record.state == JournalState::Completed
        })
        .max_by_key(|record| numeric_id(&record.id).unwrap_or(0))
        .map(|record| record.id.clone());
    Ok(latest)
}

// Follow completed changes to this exact entry backwards to a creation. A
// partial write attests only to a transition from an already proven entry;
// unrelated changes cannot bless drift, and an older match cannot trump a
// newer mismatch.
pub(super) fn wrote_entry(
    store: &SettingsStore,
    target: &Path,
    directory: &DirectoryIdentity,
    entry_path: &[&str],
    current: &Value,
) -> Result<bool, Code> {
    let Some(root) = Journal::bind(store, false)? else {
        return Ok(false);
    };
    let path: Vec<String> = entry_path.iter().map(|key| (*key).to_owned()).collect();
    let format = config_format(target)?;
    let mut expected = get_path(current, &path).cloned();
    for record in records(&root.root)?.into_iter().rev() {
        if record.state != JournalState::Completed
            || record.target_path != target
            || record.directory_identity != *directory
            || !record
                .fields
                .iter()
                .any(|field| field.path.starts_with(&path))
        {
            continue;
        }
        let parse_entry = |bytes: &[u8]| {
            document::parse(bytes, format)
                .map(|parsed| get_path(&parsed.value, &path).cloned())
                .map_err(|_| Code::OpencodeRecoveryRequired)
        };
        if parse_entry(&record.next_bytes)? != expected {
            return Ok(false);
        }
        expected = match &record.original_bytes {
            Some(bytes) => parse_entry(bytes)?,
            None => None,
        };
        if expected.is_none() {
            return Ok(true);
        }
    }
    Ok(false)
}

pub(super) fn load_completed(
    store: &SettingsStore,
    target: &Path,
    directory: &DirectoryIdentity,
    id: &str,
) -> Result<UndoRecord, Code> {
    let wanted = numeric_id(id)?;
    let Some(root) = Journal::bind(store, false)? else {
        return Err(Code::OpencodeConflict);
    };
    let all = records(&root.root)?;
    let latest = all
        .into_iter()
        .filter(|record| {
            record.target_path == target
                && record.directory_identity == *directory
                && record.state == JournalState::Completed
        })
        .max_by_key(|record| numeric_id(&record.id).unwrap_or(0));
    match latest {
        Some(record) if numeric_id(&record.id) == Ok(wanted) => Ok(record),
        _ => Err(Code::OpencodeConflict),
    }
}

pub(super) fn undo_changes(
    record: &UndoRecord,
    current: &Value,
    format: Format,
) -> Result<Vec<FieldChange>, Code> {
    validate_record(record)?;
    if record.state != JournalState::Completed
        || (record.fields.is_empty() && record.owned_plugin.is_none())
    {
        return Err(Code::OpencodeConflict);
    }
    let after_write = document::parse(&record.next_bytes, format)?.value;
    let mut changes = Vec::with_capacity(record.fields.len());
    for field in &record.fields {
        if get_path(current, &field.path) != field.after.as_ref() {
            return Err(Code::OpencodeConflict);
        }
        // Restoring a removed leaf can rebuild parents this write pruned, but
        // not ancestors it left behind and someone later removed or retyped.
        if field.before.is_some() && field.after.is_none() {
            for length in 1..field.path.len() {
                let ancestor = &field.path[..length];
                if matches!(get_path(&after_write, ancestor), Some(Value::Object(_)))
                    && !matches!(get_path(current, ancestor), Some(Value::Object(_)))
                {
                    return Err(Code::OpencodeConflict);
                }
            }
        }
        changes.push(FieldChange {
            path: field.path.clone(),
            value: field.before.clone(),
        });
    }
    Ok(changes)
}

pub(super) struct UndoPlan {
    pub(super) next: Vec<u8>,
    pub(super) fields: Vec<UndoField>,
    pub(super) owned_plugin: Option<OwnedPluginChange>,
}

// Both undo entry points use this one plan. It reverses the journaled leaves,
// restores the exact plugin-array member this journal owns (or refuses when the
// array drifted), prunes containers that only existed for the undone fields,
// and returns the metadata the new undo journal must carry.
pub(super) fn plan_undo(
    record: &UndoRecord,
    raw: &[u8],
    format: Format,
    legacy_token: Option<&str>,
) -> Result<UndoPlan, Code> {
    validate_record(record)?;
    if record.state != JournalState::Completed {
        return Err(Code::OpencodeConflict);
    }
    if let Some(dead) = legacy_token {
        if record.fields.iter().any(|field| {
            field.path.last().is_some_and(|key| key == "apiKey")
                && field.before.as_ref().and_then(Value::as_str) == Some(dead)
                && field.after.as_ref().and_then(Value::as_str) != Some(dead)
        }) {
            return Err(Code::OpencodeTokenStale);
        }
    }
    let current = document::parse(raw, format)?.value;
    let changes = undo_changes(record, &current, format)?;
    let mut next = document::apply(raw, format, &changes)?;
    next = undo_owned_plugin(record, &next, format)?;
    let original = record
        .original_bytes
        .as_deref()
        .map(|bytes| document::parse(bytes, format))
        .transpose()?
        .map_or_else(
            || Value::Object(Default::default()),
            |document| document.value,
        );
    for change in prune_changes(record, &original, &next, format)? {
        next = document::apply(&next, format, std::slice::from_ref(&change))?;
    }
    document::parse(&next, format)?;
    let fields = record
        .fields
        .iter()
        .map(|field| UndoField {
            path: field.path.clone(),
            before: field.after.clone(),
            after: field.before.clone(),
        })
        .collect();
    let owned_plugin = record
        .owned_plugin
        .as_ref()
        .map(|change| OwnedPluginChange {
            entry: change.entry.clone(),
            after: !change.after,
        });
    Ok(UndoPlan {
        next,
        fields,
        owned_plugin,
    })
}

fn undo_owned_plugin(record: &UndoRecord, raw: &[u8], format: Format) -> Result<Vec<u8>, Code> {
    let next_plugins = document::member_value_bytes(&record.next_bytes, format, "plugins")?;
    let original_plugins = match &record.original_bytes {
        Some(bytes) => document::member_value_bytes(bytes, format, "plugins")?,
        None => None,
    };
    let Some(change) = &record.owned_plugin else {
        // A plugin difference without explicit ownership cannot be attributed
        // to this write. Never guess by array position or package prefix.
        if next_plugins != original_plugins {
            return Err(Code::OpencodeConflict);
        }
        return Ok(raw.to_vec());
    };
    let next_value = journal_plugins(&record.next_bytes, format)?;
    let original_value = match &record.original_bytes {
        Some(bytes) => journal_plugins(bytes, format)?,
        None => None,
    };
    if plugin_count(next_value.as_ref(), &change.entry) != usize::from(change.after)
        || plugin_count(original_value.as_ref(), &change.entry) != usize::from(!change.after)
    {
        return Err(Code::OpencodeRecoveryRequired);
    }
    let current_plugins = document::member_value_bytes(raw, format, "plugins")?;
    if current_plugins != next_plugins {
        return Err(Code::OpencodeConflict);
    }
    match original_plugins {
        Some(original) => document::replace_member_value_bytes(raw, format, "plugins", &original),
        None => document::remove_member_bytes(raw, format, "plugins"),
    }
}

fn journal_plugins(raw: &[u8], format: Format) -> Result<Option<Value>, Code> {
    let value = document::parse(raw, format)?.value;
    let plugins = value.get("plugins").cloned();
    if plugins.as_ref().is_some_and(|value| !value.is_array()) {
        return Err(Code::OpencodeRecoveryRequired);
    }
    Ok(plugins)
}

fn plugin_count(plugins: Option<&Value>, entry: &Value) -> usize {
    plugins.and_then(Value::as_array).map_or(0, |array| {
        array.iter().filter(|value| *value == entry).count()
    })
}

pub(super) fn prune_changes(
    record: &UndoRecord,
    original: &Value,
    interim_raw: &[u8],
    format: Format,
) -> Result<Vec<FieldChange>, Code> {
    validate_record(record)?;
    let mut candidates = Vec::<(usize, Vec<String>)>::new();
    for field in &record.fields {
        if field.before.is_some() {
            continue;
        }
        for length in 1..=field.path.len() {
            let prefix = &field.path[..length];
            if get_path(original, prefix).is_none() {
                candidates.push((length, prefix.to_vec()));
            }
        }
    }
    candidates.sort_by(|left, right| right.0.cmp(&left.0).then_with(|| left.1.cmp(&right.1)));
    candidates.dedup_by(|left, right| left.1 == right.1);
    let mut current = interim_raw.to_vec();
    let mut changes = Vec::new();
    loop {
        let parsed = document::parse(&current, format)?;
        let mut chosen = None;
        for (_, path) in &candidates {
            let Some(Value::Object(map)) = get_path(&parsed.value, path) else {
                continue;
            };
            if !map.is_empty() {
                continue;
            }
            let Some(node) = node_path(&parsed.root, path) else {
                continue;
            };
            let slice = current.get(node.start..node.end).unwrap_or_default();
            if slice.windows(2).any(|pair| pair == b"//")
                || slice.windows(2).any(|pair| pair == b"/*")
            {
                continue;
            }
            chosen = Some(path.clone());
            break;
        }
        let Some(path) = chosen else {
            break;
        };
        let change = FieldChange { path, value: None };
        current = document::apply(&current, format, std::slice::from_ref(&change))?;
        changes.push(change);
    }
    Ok(changes)
}

fn get_path<'a>(value: &'a Value, path: &[String]) -> Option<&'a Value> {
    let mut current = value;
    for key in path {
        current = current.as_object()?.get(key)?;
    }
    Some(current)
}

fn node_path<'a>(node: &'a Node, path: &[String]) -> Option<&'a Node> {
    let mut current = node;
    for key in path {
        let member = current.members.iter().find(|member| &member.key == key)?;
        current = &member.value;
    }
    Some(current)
}

// Tests use the same real journal directory and file helpers above. This module
// only exposes fault injection; production never reaches it.
#[cfg(test)]
pub(super) const PREPARE_BEFORE_WRITE: &str = "prepare_before_write";
#[cfg(test)]
pub(super) const PREPARE_AFTER_WRITE: &str = "prepare_after_write";
#[cfg(test)]
pub(super) const PREPARE_AFTER_FILE_SYNC: &str = "prepare_after_file_sync";
#[cfg(test)]
pub(super) const PREPARE_AFTER_DIR_SYNC: &str = "prepare_after_dir_sync";
#[cfg(test)]
pub(super) const CREATE_PARENT_SYNC: &str = "create_parent_sync";
#[cfg(test)]
pub(super) const READDIR_AFTER_ENTRY: &str = "journal_readdir_after_entry";

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn undo_refuses_to_restore_a_retired_default_token_reference() {
        let old = format!(
            "{{file:/retired/{}/state/data-token}}",
            crate::paths::LEGACY_APP_DIR_NAME
        );
        let new = "{file:/current/ModelRouter/state/data-token}";
        let next = serde_json::json!({
            "providers": {"model-router": {"settings": {"apiKey": new}}}
        })
        .to_string()
        .into_bytes();
        let record = UndoRecord {
            version: VERSION,
            id: "1".into(),
            state: JournalState::Completed,
            target_path: PathBuf::from("/tmp/opencode.json"),
            directory_identity: DirectoryIdentity { dev: 1, ino: 2 },
            original_stamp: None,
            last_published_stamp: Some(StoredStamp {
                dev: 1,
                ino: 2,
                mode: 0o100600,
                modified_secs: 1,
                modified_nanos: 0,
            }),
            original_bytes: None,
            next_bytes: next.clone(),
            fields: vec![UndoField {
                path: vec![
                    "providers".into(),
                    "model-router".into(),
                    "settings".into(),
                    "apiKey".into(),
                ],
                before: Some(serde_json::json!(old)),
                after: Some(serde_json::json!(new)),
            }],
            owned_plugin: None,
        };
        assert_eq!(
            plan_undo(&record, &next, Format::Json, Some(&old)).err(),
            Some(Code::OpencodeTokenStale)
        );
        assert!(plan_undo(&record, &next, Format::Json, None).is_ok());
    }

    fn package_reset_record() -> UndoRecord {
        let next = serde_json::json!({
            "providers": {"sluice": {"models": {"build": {}}}}
        })
        .to_string()
        .into_bytes();
        UndoRecord {
            version: VERSION,
            id: "1".into(),
            state: JournalState::Completed,
            target_path: PathBuf::from("/tmp/opencode.json"),
            directory_identity: DirectoryIdentity { dev: 1, ino: 2 },
            original_stamp: None,
            last_published_stamp: Some(StoredStamp {
                dev: 1,
                ino: 2,
                mode: 0o100600,
                modified_secs: 1,
                modified_nanos: 0,
            }),
            original_bytes: Some(
                serde_json::json!({
                    "providers": {"sluice": {"models": {"build": {
                        "package": "@opencode/ai/providers/openai-compatible"
                    }}}}
                })
                .to_string()
                .into_bytes(),
            ),
            next_bytes: next,
            fields: vec![UndoField {
                path: vec![
                    "providers".into(),
                    "sluice".into(),
                    "models".into(),
                    "build".into(),
                    "package".into(),
                ],
                before: Some(serde_json::json!(
                    "@opencode/ai/providers/openai-compatible"
                )),
                after: None,
            }],
            owned_plugin: None,
        }
    }

    #[test]
    fn undo_refuses_to_recreate_a_deleted_provider_or_route() {
        let record = package_reset_record();
        // The write removed the package override; undo restores it. That must
        // not resurrect a provider or route the user deleted afterwards.
        for current in [
            serde_json::json!({"providers": {}}),
            serde_json::json!({"providers": {"sluice": {"models": {}}}}),
            serde_json::json!({"providers": {"sluice": "gone"}}),
        ] {
            assert_eq!(
                undo_changes(&record, &current, Format::Json).err(),
                Some(Code::OpencodeConflict),
                "{current}"
            );
        }
        // The container still exists: restoring one leaf is allowed and writes
        // only that leaf.
        let current = serde_json::json!({
            "providers": {"sluice": {"models": {"build": {}}}}
        });
        let changes = undo_changes(&record, &current, Format::Json).unwrap();
        assert_eq!(changes.len(), 1);
        assert_eq!(
            changes[0].value,
            Some(serde_json::json!(
                "@opencode/ai/providers/openai-compatible"
            ))
        );
        let applied =
            document::apply(current.to_string().as_bytes(), Format::Json, &changes).unwrap();
        let value: Value = serde_json::from_slice(&applied).unwrap();
        assert_eq!(
            value["providers"]["sluice"]["models"]["build"]["package"],
            "@opencode/ai/providers/openai-compatible"
        );
    }

    #[test]
    fn undo_of_pruning_restores_route_only_if_surviving_ancestors_remain() {
        let mut added = package_reset_record();
        let original = br#"{"providers":{"sluice":{"name":"Sluice"},"other":{}}}"#;
        let saved = br#"{"providers":{"sluice":{"name":"Sluice","models":{"build":{"package":"chat"}}},"other":{}}}"#;
        added.original_bytes = Some(original.to_vec());
        added.next_bytes = saved.to_vec();
        added.fields[0].before = None;
        added.fields[0].after = Some(serde_json::json!("chat"));

        let pruned = plan_undo(&added, saved, Format::Json, None).unwrap();
        assert_eq!(
            document::parse(&pruned.next, Format::Json).unwrap().value,
            document::parse(original, Format::Json).unwrap().value
        );
        let undone = UndoRecord {
            id: "2".into(),
            original_bytes: Some(added.next_bytes.clone()),
            next_bytes: pruned.next,
            fields: pruned.fields,
            ..added
        };

        let edited = br#"{"providers":{"sluice":{"name":"Renamed"},"other":{"keep":true}}}"#;
        let restored = plan_undo(&undone, edited, Format::Json, None).unwrap();
        assert_eq!(
            document::parse(&restored.next, Format::Json).unwrap().value,
            serde_json::json!({"providers": {
                "sluice": {"name": "Renamed", "models": {"build": {"package": "chat"}}},
                "other": {"keep": true}
            }})
        );

        let deleted = br#"{"providers":{"other":{"keep":true}}}"#;
        assert_eq!(
            plan_undo(&undone, deleted, Format::Json, None).err(),
            Some(Code::OpencodeConflict)
        );
    }

    #[test]
    fn readdir_null_distinguishes_eof_from_error() {
        assert_eq!(entry_result(std::ptr::null_mut(), 0), Ok(None));
        assert_eq!(
            entry_result(std::ptr::null_mut(), libc::EIO),
            Err(Code::OpencodeRecoveryRequired)
        );
    }
}
