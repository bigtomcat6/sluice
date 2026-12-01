//! Safe extraction of an authenticated updater archive into a private staging
//! directory.
//!
//! This module is deliberately not declared in `main.rs`: it exposes no native
//! command, IPC, launcher or WebView entry and is compiled only by the
//! dedicated `tests/update_extract.rs` fixture target. A later slice validates
//! the staged bundle and exchanges it with the installed App.
//!
//! Input is [`VerifiedArchive`], whose private descriptor has already been
//! hashed and rewound by `update::signature`. Extraction consumes that same
//! descriptor; it never accepts or reopens a path, so the bytes written are the
//! bytes that were authenticated.
//!
//! The expected artifact is the gzip tar that
//! `scripts/release/updater_artifacts.py` produces with Python's PAX writer:
//! one `Sluice.app/` root written first, bundle-relative members in sorted
//! order, and local PAX records for long names and sub-second times. Only
//! regular files, directories and relative symlinks are accepted. Every member
//! path must be under the single root, contain no empty, `.` or `..` component,
//! not repeat or case-alias a previous member, and have an already-created real
//! directory as its parent. No member is ever written through a symlink parent.
//! The archive must end in zero padding after its final member.
//!
//! Tar extensions are interpreted here rather than by `tar::Archive`: a local
//! PAX header may only carry fields this extractor understands, its bytes are
//! bounded, and a `size` record is refused because it would make the stream
//! layout ambiguous. Hard links, devices, FIFOs, sparse members, GNU long-name
//! records and global PAX headers fail closed.
//!
//! Symlink targets are resolved with the symlinks already created, bounded by a
//! hop count, so `..` cannot leave `Sluice.app` either directly or through
//! a chain of in-bundle links. After the final member, every link is resolved
//! again against the complete set of links, so a target that was a forward
//! reference when it was created cannot acquire a different depth through a
//! later link (including the case aliases an APFS volume folds together).
//! Bounds cover the authenticated input length, decompressed bytes, record
//! count, PAX bytes, path and link lengths, one file, all file bytes and
//! trailing tar padding. Decompression stops as soon as the decompressed
//! ceiling is crossed, so a gzip bomb cannot fill the staging volume.
//!
//! Trust in the staging tree is bound to opened descriptors, never to an
//! ambient path. The requested parent must be absolute, resolve without any
//! symlink component, and every component must be root-owned or owned by this
//! user, not group/other writable, and carry no ACL that grants another
//! principal write authority; the final parent must be private to this user
//! (`0700`). The staging directory is created and re-opened with `O_NOFOLLOW`
//! relative to that bound parent descriptor, forced to `0700`, and rejected if
//! its uid, mode or inherited extended ACL is not private. Removal walks the
//! opened directory descriptors with `unlinkat`, so a moved ancestor can never
//! redirect cleanup at a replacement tree. Producer modes are applied only
//! after every member exists, deepest directory first, so a restrictive
//! producer mode cannot block extraction of its own children. Ownership,
//! timestamps and extended attributes are not copied: the staging user owns
//! the result, and the caller later verifies the bundle signature and its
//! signed resources on those exact bytes and modes.

use super::signature::{VerifiedArchive, MAX_ARTIFACT_BYTES};
use crate::{
    error::Code,
    manager::hash::{sha256_bytes, sha256_reader},
};
use flate2::bufread::MultiGzDecoder;
use std::{
    collections::{HashMap, VecDeque},
    error::Error,
    ffi::{CStr, CString, OsStr, OsString},
    fmt,
    fs::{self, File},
    io::{self, BufRead, BufReader, Read, Seek, Write},
    os::{
        fd::{AsRawFd, FromRawFd},
        unix::{ffi::OsStrExt, fs::MetadataExt},
    },
    path::{Component, Path, PathBuf},
    sync::{
        atomic::{AtomicBool, AtomicU64, Ordering},
        Arc,
    },
    time::{SystemTime, UNIX_EPOCH},
};

/// The one root the updater producer writes. Any second root or unrelated
/// top-level name is not an App archive this updater can install.
pub(crate) const BUNDLE_ROOT: &[u8] = b"Sluice.app";

/// Working buffer for file and trailing-stream reads; never a content bound.
const READ_CHUNK_BYTES: usize = 64 * 1024;
/// `tarfile` ends the archive with zero record padding.
const TAR_PADDING_BYTES: u64 = 64 * 1024;
/// A longer symlink chain than any framework layout needs and a finite bound
/// against an expansion cycle that never reaches a concrete member.
const LINK_HOPS: usize = 40;
/// A target path resolved through links cannot need more components than the
/// longest permitted path.
const MAX_RESOLVED_COMPONENTS: usize = 512;
const MAX_PATH_BYTES: usize = 1024;
const MAX_LINK_BYTES: usize = 1024;

const ARCHIVE_EMPTY: &str = "verified archive is empty";
const ARCHIVE_TOO_LARGE: &str = "verified archive exceeds its extraction bound";
const ARCHIVE_LENGTH_CHANGED: &str = "verified archive length changed after verification";
const ARCHIVE_POSITION: &str = "verified archive is not positioned at its start";
const STAGING_PARENT: &str = "staging parent is not a private absolute directory";
const STAGING_CREATE: &str = "private staging directory could not be created";
const STAGING_PRIVATE: &str = "private staging directory is not owner-controlled";
const ARCHIVE_FORMAT: &str = "archive is not a gzip tar bundle";
const ARCHIVE_LIMIT: &str = "archive exceeds extraction bounds";
const ARCHIVE_PATH: &str = "archive member path is not a safe bundle-relative path";
const ARCHIVE_OUTSIDE: &str = "archive member is outside the app bundle";
const ARCHIVE_DUPLICATE: &str = "archive repeats or aliases a member";
const ARCHIVE_ROOT_MISSING: &str = "archive does not contain the app bundle root";
const ARCHIVE_ROOT_INVALID: &str = "archive root is not a directory";
const ARCHIVE_PARENT: &str = "archive member has no preceding real parent directory";
const ARCHIVE_TYPE: &str = "archive member type is not supported";
const ARCHIVE_MODE: &str = "archive member mode is not a plain permission";
const ARCHIVE_FILE_TOO_LARGE: &str = "archive file exceeds extraction bounds";
const ARCHIVE_TRUNCATED: &str = "archive ended inside a member";
const ARCHIVE_LINK: &str = "archive link target is outside the app bundle";
const ARCHIVE_LINK_INVALID: &str = "archive link target is not a safe relative path";
const ARCHIVE_TAIL: &str = "archive has data after its final member";
const ARCHIVE_EXTENSION: &str = "archive extension records are malformed or unsupported";
const STAGING_IO: &str = "archive could not be written to private staging";
const STAGING_CHANGED: &str = "staged App no longer matches the authenticated archive";

/// Apple extended-ACL calls. `libc` 0.2 exposes no `acl_*` bindings, so the
/// read-only subset needed to prove a directory grants no other principal
/// write authority is declared here. The declarations match `<sys/acl.h>`.
mod apple_acl {
    use libc::{c_int, c_void};

    pub(super) const ACL_TYPE_EXTENDED: c_int = 0x0000_0100;
    pub(super) const ACL_FIRST_ENTRY: c_int = 0;
    pub(super) const ACL_NEXT_ENTRY: c_int = -1;
    pub(super) const ACL_EXTENDED_ALLOW: c_int = 1;
    pub(super) const ACL_EXTENDED_DENY: c_int = 2;

    /// Permissions that let another principal add, replace or remove entries,
    /// rewrite metadata, or take the object over: write_data/add_file, delete,
    /// append_data/add_subdirectory, delete_child, write_attributes,
    /// write_extattributes, write_security, change_owner.
    pub(super) const ACL_WRITE_MASK: u64 =
        (1 << 2) | (1 << 4) | (1 << 5) | (1 << 6) | (1 << 8) | (1 << 10) | (1 << 12) | (1 << 13);

    pub(super) type Acl = *mut c_void;
    pub(super) type AclEntry = *mut c_void;

    extern "C" {
        pub(super) fn acl_get_fd_np(fd: c_int, acl_type: c_int) -> Acl;
        pub(super) fn acl_get_entry(acl: Acl, entry_id: c_int, entry: *mut AclEntry) -> c_int;
        pub(super) fn acl_get_tag_type(entry: AclEntry, tag_type: *mut c_int) -> c_int;
        pub(super) fn acl_get_permset_mask_np(entry: AclEntry, mask: *mut u64) -> c_int;
        pub(super) fn acl_free(object: *mut c_void) -> c_int;
        pub(super) fn __error() -> *mut c_int;
    }

    /// Clear this thread's errno so a failed ACL call that happens not to set
    /// it cannot be mistaken for the benign "no extended ACL" result.
    pub(super) fn clear_errno() {
        unsafe {
            *__error() = 0;
        }
    }

    pub(super) fn errno() -> c_int {
        unsafe { *__error() }
    }
}

/// Frees an ACL handle returned by `acl_get_fd_np` on every exit path.
struct AclHandle(apple_acl::Acl);

impl Drop for AclHandle {
    fn drop(&mut self) {
        unsafe {
            apple_acl::acl_free(self.0);
        }
    }
}

/// Whether the directory behind this descriptor has no extended ACL, or only
/// entries that cannot grant another principal write authority.
///
/// A missing ACL is reported as `NULL` with `ENOENT`; any other error means
/// the ACL could not be established, so it fails closed. Allow entries are not
/// qualified by principal: refusing any allow entry with a write bit keeps the
/// check independent of group membership.
fn acl_has_no_write_grant(directory: &File) -> bool {
    acl_inspect(directory, true)
}

/// A private staging directory additionally must not grant another principal
/// even read or search access, so no allow entry of any kind is accepted.
fn acl_is_private(directory: &File) -> bool {
    acl_inspect(directory, false)
}

fn acl_inspect(directory: &File, allow_read_only: bool) -> bool {
    apple_acl::clear_errno();
    let acl =
        unsafe { apple_acl::acl_get_fd_np(directory.as_raw_fd(), apple_acl::ACL_TYPE_EXTENDED) };
    if acl.is_null() {
        return apple_acl::errno() == libc::ENOENT;
    }
    let acl = AclHandle(acl);
    let mut entry_id = apple_acl::ACL_FIRST_ENTRY;
    loop {
        let mut entry: apple_acl::AclEntry = std::ptr::null_mut();
        apple_acl::clear_errno();
        if unsafe { apple_acl::acl_get_entry(acl.0, entry_id, &mut entry) } != 0 {
            // `acl_get_entry` signals the end of the list with -1 and EINVAL.
            // A failed first entry or any other error leaves the ACL unknown.
            return entry_id == apple_acl::ACL_NEXT_ENTRY && apple_acl::errno() == libc::EINVAL;
        }
        let mut tag = 0;
        let mut mask = 0_u64;
        if unsafe { apple_acl::acl_get_tag_type(entry, &mut tag) } != 0
            || unsafe { apple_acl::acl_get_permset_mask_np(entry, &mut mask) } != 0
        {
            return false;
        }
        match tag {
            apple_acl::ACL_EXTENDED_DENY => {}
            apple_acl::ACL_EXTENDED_ALLOW
                if allow_read_only && mask & apple_acl::ACL_WRITE_MASK == 0 => {}
            _ => return false,
        }
        entry_id = apple_acl::ACL_NEXT_ENTRY;
    }
}

/// Bounds applied before and during decompression. The defaults match the
/// artifact ceiling plus room for the decompressed bundle; tests inject small
/// values so boundary behavior is covered without large fixtures.
#[derive(Clone, Copy, Debug)]
pub(crate) struct ExtractionLimits {
    pub(crate) max_archive_bytes: u64,
    pub(crate) max_bundle_bytes: u64,
    pub(crate) max_file_bytes: u64,
    pub(crate) max_entries: usize,
    pub(crate) max_pax_bytes: u64,
    pub(crate) max_path_bytes: usize,
    pub(crate) max_component_bytes: usize,
    pub(crate) max_link_bytes: usize,
    pub(crate) max_padding_bytes: u64,
}

impl Default for ExtractionLimits {
    fn default() -> Self {
        Self {
            max_archive_bytes: MAX_ARTIFACT_BYTES as u64,
            max_bundle_bytes: 2 * MAX_ARTIFACT_BYTES as u64,
            max_file_bytes: MAX_ARTIFACT_BYTES as u64,
            max_entries: 100_000,
            max_pax_bytes: 64 * 1024,
            max_path_bytes: MAX_PATH_BYTES,
            max_component_bytes: 255,
            max_link_bytes: MAX_LINK_BYTES,
            max_padding_bytes: TAR_PADDING_BYTES,
        }
    }
}

/// Fixed, non-sensitive extraction failure. No path, link target or archive
/// bytes enter this type.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub(crate) struct ExtractError {
    code: Code,
    detail: &'static str,
}

impl ExtractError {
    fn new(code: Code, detail: &'static str) -> Self {
        Self { code, detail }
    }

    pub(crate) fn code(self) -> Code {
        self.code
    }
}

impl fmt::Display for ExtractError {
    fn fmt(&self, formatter: &mut fmt::Formatter<'_>) -> fmt::Result {
        write!(formatter, "{}: {}", self.code, self.detail)
    }
}

impl Error for ExtractError {}

/// One staging directory bound to the descriptor that created it. Removal is
/// relative to the opened parent and directory, so a renamed ancestor cannot
/// redirect it at a replacement tree.
struct StagingTree {
    parent: File,
    directory: File,
    name: OsString,
    remove: bool,
}

impl StagingTree {
    fn directory(&self) -> &File {
        &self.directory
    }

    /// Whether `staging_path` still names the parent and directory descriptor
    /// pair this tree was created from, rather than a replacement path.
    fn matches_path(&self, staging_path: &Path) -> bool {
        let Some(parent) = staging_path.parent() else {
            return false;
        };
        path_matches_identity(parent, &self.parent)
            && path_matches_identity(staging_path, &self.directory)
    }
}

impl Drop for StagingTree {
    fn drop(&mut self) {
        let Ok(name) = c_name(self.name.as_bytes()) else {
            return;
        };
        if !self.remove || !directory_name_matches(&self.parent, &name, &self.directory) {
            return;
        }
        let _ = remove_tree_contents(&self.directory);
        // Cleaning through the descriptor can take time; re-check the name at rmdir.
        if directory_name_matches(&self.parent, &name, &self.directory) {
            unsafe {
                libc::unlinkat(self.parent.as_raw_fd(), name.as_ptr(), libc::AT_REMOVEDIR);
            }
        }
    }
}

/// A complete bundle extracted below a private staging directory this process
/// owns. Dropping the value removes the staging tree through its bound
/// descriptors unless ownership is transferred for a verified exchange.
pub(crate) struct StagedApp {
    staging: StagingTree,
    root: File,
    tree_digest: [u8; 32],
    staging_path: PathBuf,
    bundle_path: PathBuf,
    entries: usize,
    bytes: u64,
}

impl StagedApp {
    pub(crate) fn staging_node(&self) -> Result<(u64, u64), ExtractError> {
        directory_node(self.staging.directory())
    }

    pub(crate) fn app_node(&self) -> Result<(u64, u64), ExtractError> {
        directory_node(&self.root)
    }

    /// Compare the actual tree with the archive-derived digest, never following links.
    pub(crate) fn verify_tree(&self) -> Result<(), ExtractError> {
        let changed = || ExtractError::new(Code::BundleMismatch, STAGING_CHANGED);
        let matches_paths = || {
            self.staging.matches_path(&self.staging_path)
                && path_matches_identity(&self.bundle_path, &self.root)
        };
        if !matches_paths() {
            return Err(changed());
        }
        let mut tree = TreeDigest::default();
        let (mut entries, mut bytes) = (self.entries - 1, self.bytes);
        tree.observe(
            &self.root,
            b".",
            &mut BUNDLE_ROOT.to_vec(),
            &mut entries,
            &mut bytes,
        )
        .map_err(|_| changed())?;
        if tree.finish() != self.tree_digest || !matches_paths() {
            return Err(changed());
        }
        Ok(())
    }

    /// Disable cleanup but keep the extraction descriptors pinned through the swap.
    pub(crate) fn disarm_cleanup(&mut self) {
        self.staging.remove = false;
    }

    /// The newly-created private directory under the requested parent.
    pub(crate) fn staging_path(&self) -> &Path {
        &self.staging_path
    }

    /// The extracted `Sluice.app` inside [`Self::staging_path`].
    pub(crate) fn bundle_path(&self) -> &Path {
        &self.bundle_path
    }

    /// Number of accepted tar members, excluding extension records.
    pub(crate) fn entries(&self) -> usize {
        self.entries
    }

    /// Sum of regular-file bytes written.
    pub(crate) fn bytes(&self) -> u64 {
        self.bytes
    }

    /// Hand the staging tree to the caller, who must then remove or replace it.
    pub(crate) fn into_parts(mut self) -> (PathBuf, PathBuf) {
        self.disarm_cleanup();
        (self.staging_path, self.bundle_path)
    }
}

/// Extract the exact bytes behind an authenticated descriptor into a fresh
/// private directory below `staging_parent`, which must be an absolute,
/// descriptor-bound private directory on the install volume.
pub(crate) fn extract_verified_app(
    archive: VerifiedArchive,
    staging_parent: &Path,
) -> Result<StagedApp, ExtractError> {
    let length = archive.len();
    extract_archive(
        archive.into_file(),
        length,
        staging_parent,
        &ExtractionLimits::default(),
    )
}

/// Test-only seam for adversarial archives that cannot carry an authentic
/// signature. Production can only reach the extractor through
/// [`VerifiedArchive`].
#[cfg(test)]
pub(crate) fn extract_archive_for_test(
    file: File,
    length: u64,
    staging_parent: &Path,
    limits: &ExtractionLimits,
) -> Result<StagedApp, ExtractError> {
    extract_archive(file, length, staging_parent, limits)
}

fn extract_archive(
    mut file: File,
    length: u64,
    staging_parent: &Path,
    limits: &ExtractionLimits,
) -> Result<StagedApp, ExtractError> {
    if length == 0 {
        return Err(ExtractError::new(Code::BundleMismatch, ARCHIVE_EMPTY));
    }
    if length > limits.max_archive_bytes {
        return Err(ExtractError::new(Code::TooLarge, ARCHIVE_TOO_LARGE));
    }
    if file
        .stream_position()
        .map_err(|_| ExtractError::new(Code::Io, ARCHIVE_POSITION))?
        != 0
    {
        return Err(ExtractError::new(Code::Io, ARCHIVE_POSITION));
    }
    if file
        .metadata()
        .map_err(|_| ExtractError::new(Code::Io, ARCHIVE_POSITION))?
        .len()
        != length
    {
        return Err(ExtractError::new(
            Code::BundleMismatch,
            ARCHIVE_LENGTH_CHANGED,
        ));
    }

    // All parent and staging trust is established before the first archive
    // byte is read or any bundle content is written.
    let (staging, staging_path) = create_private_staging(staging_parent)?;
    match extract_into(staging.directory(), file, limits) {
        Ok(state) => {
            let root = state.root.expect("successful extraction has an App root");
            let bundle_path = staging_path.join(OsStr::from_bytes(BUNDLE_ROOT));
            // The caller receives a path to the tree it will verify next; it
            // must still name the exact descriptor pair written here.
            if !staging.matches_path(&staging_path) || !path_matches_identity(&bundle_path, &root) {
                drop(staging);
                return Err(staging_parent_error());
            }
            Ok(StagedApp {
                staging,
                root,
                tree_digest: state.tree.finish(),
                bundle_path,
                staging_path,
                entries: state.entries,
                bytes: state.bytes,
            })
        }
        Err(error) => {
            // Writer modes may already have been applied before a late
            // failure; the bound descriptor cleanup restores and removes it.
            drop(staging);
            Err(error)
        }
    }
}

fn extract_into<'a>(
    staging: &File,
    file: File,
    limits: &'a ExtractionLimits,
) -> Result<ExtractState<'a>, ExtractError> {
    let exceeded = Arc::new(AtomicBool::new(false));
    let reader = BoundedReader {
        inner: MultiGzDecoder::new(BufReader::with_capacity(READ_CHUNK_BYTES, file)),
        remaining: limits.max_bundle_bytes,
        exceeded: exceeded.clone(),
    };
    let mut archive = tar::Archive::new(reader);
    let mut state = ExtractState::new(limits, exceeded.clone());
    {
        let records = archive
            .entries()
            .map_err(|error| input_error(&error, &exceeded))?
            .raw(true);
        for record in records {
            let mut record = record.map_err(|error| input_error(&error, &exceeded))?;
            state.accept_record(staging, &mut record)?;
        }
        state.finish()?;
    }
    drain_trailer(archive.into_inner(), limits)?;
    Ok(state)
}

fn create_private_staging(parent: &Path) -> Result<(StagingTree, PathBuf), ExtractError> {
    let (parent_directory, parent_path) = open_private_staging_parent(parent)?;
    let (directory, name) = create_staging_directory(&parent_directory)?;

    // The returned path is only meaningful if it still names the parent the
    // staging entry was created in. A moved ancestor leaves the bound
    // descriptors correct but the path stale, so refuse instead of handing the
    // caller a path to a replacement tree.
    if !path_matches_identity(&parent_path, &parent_directory) {
        drop(StagingTree {
            parent: parent_directory,
            directory,
            name,
            remove: true,
        });
        return Err(staging_parent_error());
    }
    let staging_path = parent_path.join(&name);
    Ok((
        StagingTree {
            parent: parent_directory,
            directory,
            name,
            remove: true,
        },
        staging_path,
    ))
}

/// Open every component of the absolute staging parent without following a
/// symlink and prove the whole chain is owner-controlled and not writable by
/// another principal. The returned descriptor is the identity the staging
/// entry is created under; no later operation resolves the path again.
fn open_private_staging_parent(path: &Path) -> Result<(File, PathBuf), ExtractError> {
    if !valid_staging_parent(path) {
        return Err(staging_parent_error());
    }
    let root = File::open("/").map_err(|_| staging_parent_error())?;
    let root_metadata = root.metadata().map_err(|_| staging_parent_error())?;
    let uid = unsafe { libc::getuid() };
    if !root_metadata.is_dir()
        || !trusted_intermediate(&root_metadata, uid)
        || !acl_has_no_write_grant(&root)
    {
        return Err(staging_parent_error());
    }

    let parts = path.components().skip(1).collect::<Vec<_>>();
    let last = parts
        .len()
        .checked_sub(1)
        .ok_or_else(staging_parent_error)?;
    let mut directory = root;
    let mut rebuilt = PathBuf::from("/");
    for (index, part) in parts.iter().enumerate() {
        let Component::Normal(name) = part else {
            return Err(staging_parent_error());
        };
        rebuilt.push(name);
        // The path stat must name the same directory the descriptor binds;
        // comparing both facts catches a component replaced between them.
        let before = fs::symlink_metadata(&rebuilt).map_err(|_| staging_parent_error())?;
        if before.file_type().is_symlink() {
            return Err(staging_parent_error());
        }
        let opened =
            open_directory(&directory, name.as_bytes()).map_err(|_| staging_parent_error())?;
        let metadata = opened.metadata().map_err(|_| staging_parent_error())?;
        if !metadata.is_dir() || metadata.dev() != before.dev() || metadata.ino() != before.ino() {
            return Err(staging_parent_error());
        }
        let trusted = if index == last {
            // The final parent is the immediate container of the staging
            // entry, so it must be fully private to this user.
            metadata.uid() == uid && metadata.mode() & 0o077 == 0
        } else {
            trusted_intermediate(&metadata, uid)
        };
        if !trusted || !acl_has_no_write_grant(&opened) {
            return Err(staging_parent_error());
        }
        directory = opened;
    }
    Ok((directory, rebuilt))
}

fn trusted_intermediate(metadata: &fs::Metadata, euid: u32) -> bool {
    (metadata.uid() == 0 || metadata.uid() == euid) && metadata.mode() & 0o022 == 0
}

/// Absolute, lexically normal, and free of path components that a descriptor
/// walk cannot bind directly.
fn valid_staging_parent(path: &Path) -> bool {
    let bytes = path.as_os_str().as_bytes();
    path.is_absolute()
        && !path
            .components()
            .any(|component| matches!(component, Component::CurDir | Component::ParentDir))
        && !bytes.windows(3).any(|window| window == b"/./")
        && !bytes.windows(2).any(|window| window == b"//")
}

fn create_staging_directory(parent: &File) -> Result<(File, OsString), ExtractError> {
    let mut created = None;
    for _ in 0..32 {
        let name = staging_name();
        let c_name = CString::new(name.as_bytes())
            .map_err(|_| ExtractError::new(Code::Io, STAGING_CREATE))?;
        let result = unsafe { libc::mkdirat(parent.as_raw_fd(), c_name.as_ptr(), 0o700) };
        if result == 0 {
            created = Some((name, c_name));
            break;
        }
        if io::Error::last_os_error().raw_os_error() != Some(libc::EEXIST) {
            return Err(ExtractError::new(Code::Io, STAGING_CREATE));
        }
    }
    let Some((name, c_name)) = created else {
        return Err(ExtractError::new(Code::Io, STAGING_CREATE));
    };
    let directory = match open_directory(parent, name.as_bytes()) {
        Ok(directory) => directory,
        Err(_) => {
            unsafe {
                libc::unlinkat(parent.as_raw_fd(), c_name.as_ptr(), libc::AT_REMOVEDIR);
            }
            return Err(ExtractError::new(Code::Io, STAGING_CREATE));
        }
    };

    // `mkdirat` already used 0700 and the umask can only clear bits, but the
    // explicit chmod plus descriptor facts prove the exact final state. An
    // inherited ACL is checked on the opened directory itself.
    if unsafe { libc::fchmod(directory.as_raw_fd(), 0o700) } != 0 {
        let _ = remove_tree_contents(&directory);
        drop(directory);
        unsafe {
            libc::unlinkat(parent.as_raw_fd(), c_name.as_ptr(), libc::AT_REMOVEDIR);
        }
        return Err(ExtractError::new(Code::Io, STAGING_CREATE));
    }
    let metadata = match directory.metadata() {
        Ok(metadata) => metadata,
        Err(_) => {
            let _ = remove_tree_contents(&directory);
            drop(directory);
            unsafe {
                libc::unlinkat(parent.as_raw_fd(), c_name.as_ptr(), libc::AT_REMOVEDIR);
            }
            return Err(ExtractError::new(Code::Io, STAGING_CREATE));
        }
    };
    if !metadata.is_dir()
        || metadata.uid() != unsafe { libc::getuid() }
        || metadata.mode() & 0o777 != 0o700
        || !acl_is_private(&directory)
    {
        let _ = remove_tree_contents(&directory);
        drop(directory);
        unsafe {
            libc::unlinkat(parent.as_raw_fd(), c_name.as_ptr(), libc::AT_REMOVEDIR);
        }
        return Err(ExtractError::new(Code::Io, STAGING_PRIVATE));
    }
    Ok((directory, name))
}

fn staging_name() -> OsString {
    static SEQUENCE: AtomicU64 = AtomicU64::new(0);
    let sequence = SEQUENCE.fetch_add(1, Ordering::Relaxed);
    let nanos = SystemTime::now()
        .duration_since(UNIX_EPOCH)
        .unwrap_or_default()
        .as_nanos();
    OsString::from(format!(
        ".Sluice-update-{:x}-{sequence:x}-{nanos:x}",
        std::process::id()
    ))
}

fn path_matches_identity(path: &Path, file: &File) -> bool {
    let (Ok(metadata), Ok(bound)) = (fs::symlink_metadata(path), file.metadata()) else {
        return false;
    };
    metadata.file_type().is_dir() && metadata.dev() == bound.dev() && metadata.ino() == bound.ino()
}

fn directory_node(directory: &File) -> Result<(u64, u64), ExtractError> {
    let metadata = directory.metadata().map_err(io_error)?;
    Ok((metadata.dev(), metadata.ino()))
}

fn stat_at(parent: &File, name: &CStr) -> io::Result<libc::stat> {
    let mut stat = unsafe { std::mem::zeroed() };
    if unsafe {
        libc::fstatat(
            parent.as_raw_fd(),
            name.as_ptr(),
            &mut stat,
            libc::AT_SYMLINK_NOFOLLOW,
        )
    } != 0
    {
        return Err(io::Error::last_os_error());
    }
    Ok(stat)
}

fn directory_name_matches(parent: &File, name: &CStr, directory: &File) -> bool {
    let (Ok(bound), Ok(named)) = (directory.metadata(), stat_at(parent, name)) else {
        return false;
    };
    named.st_mode & libc::S_IFMT == libc::S_IFDIR
        && named.st_dev as u64 == bound.dev()
        && named.st_ino == bound.ino()
}

/// Hash the producer's package representation: names, node types, permissions,
/// file data and literal symlink targets, not filesystem-assigned metadata.
#[derive(Default)]
struct TreeDigest(Vec<[u8; 32]>);

impl TreeDigest {
    fn add(&mut self, path: &[u8], kind: u8, mode: u32, payload: &[u8]) {
        let path = path.strip_suffix(b"/").unwrap_or(path);
        // NUL cannot occur in a path; the type and mode have fixed widths.
        let record = [path, &[0, kind], &mode.to_be_bytes(), payload].concat();
        self.0.push(sha256_bytes(&record));
    }

    fn finish(mut self) -> [u8; 32] {
        // Paths are in each fixed-size record hash; traversal order is immaterial.
        self.0.sort_unstable();
        sha256_bytes(self.0.as_flattened())
    }

    fn observe(
        &mut self,
        parent: &File,
        name: &[u8],
        path: &mut Vec<u8>,
        entries: &mut usize,
        bytes: &mut u64,
    ) -> io::Result<()> {
        let changed = || io::Error::from(io::ErrorKind::InvalidData);
        if path.len() > MAX_PATH_BYTES {
            return Err(changed());
        }
        let c_name = c_name(name)?;
        let before = stat_at(parent, &c_name)?;
        let mode = u32::from(before.st_mode & 0o7777);
        match before.st_mode & libc::S_IFMT {
            libc::S_IFDIR => {
                let directory = open_directory(parent, name)?;
                if !directory_name_matches(parent, &c_name, &directory) {
                    return Err(changed());
                }
                self.add(path, b'd', mode, b"");
                let length = path.len();
                let children = read_directory_names(&directory, *entries)?;
                *entries -= children.len();
                for child in children {
                    path.push(b'/');
                    path.extend_from_slice(&child);
                    self.observe(&directory, &child, path, entries, bytes)?;
                    path.truncate(length);
                }
            }
            libc::S_IFREG if before.st_nlink == 1 => {
                let size = u64::try_from(before.st_size).map_err(|_| changed())?;
                *bytes = bytes.checked_sub(size).ok_or_else(changed)?;
                let fd = unsafe {
                    libc::openat(
                        parent.as_raw_fd(),
                        c_name.as_ptr(),
                        libc::O_RDONLY | libc::O_NOFOLLOW | libc::O_NONBLOCK | libc::O_CLOEXEC,
                    )
                };
                if fd < 0 {
                    return Err(io::Error::last_os_error());
                }
                let file = unsafe { File::from_raw_fd(fd) };
                let metadata = file.metadata()?;
                if !metadata.is_file()
                    || metadata.dev() != before.st_dev as u64
                    || metadata.ino() != before.st_ino
                    || metadata.len() != size
                {
                    return Err(changed());
                }
                let mut input = file.take(size + 1);
                let digest = sha256_reader(&mut input)?;
                if input.limit() != 1 {
                    return Err(changed());
                }
                self.add(path, b'f', mode, digest.as_bytes());
            }
            libc::S_IFLNK => {
                let mut target = [0_u8; MAX_LINK_BYTES + 1];
                let len = unsafe {
                    libc::readlinkat(
                        parent.as_raw_fd(),
                        c_name.as_ptr(),
                        target.as_mut_ptr().cast(),
                        target.len(),
                    )
                };
                if len <= 0 || len as usize == target.len() {
                    return Err(changed());
                }
                self.add(path, b'l', 0, &target[..len as usize]);
            }
            _ => return Err(changed()),
        }
        let after = stat_at(parent, &c_name)?;
        if before.st_dev != after.st_dev
            || before.st_ino != after.st_ino
            || before.st_mode != after.st_mode
            || before.st_nlink != after.st_nlink
            || before.st_size != after.st_size
            || before.st_ctime != after.st_ctime
            || before.st_ctime_nsec != after.st_ctime_nsec
            || before.st_mtime != after.st_mtime
            || before.st_mtime_nsec != after.st_mtime_nsec
        {
            return Err(changed());
        }
        Ok(())
    }
}

fn staging_parent_error() -> ExtractError {
    ExtractError::new(Code::InvalidRequest, STAGING_PARENT)
}

/// Local PAX fields that change what a member means. Every other accepted key
/// is metadata this extractor deliberately does not apply.
#[derive(Default)]
struct PaxFields {
    path: Option<Vec<u8>>,
    linkpath: Option<Vec<u8>>,
}

/// One validated member path. `components[0]` is the fixed root; `key` is its
/// ASCII-lowercased spelling, which refuses duplicates and case-insensitive
/// aliases before the filesystem sees the second name.
struct MemberPath {
    components: Vec<Vec<u8>>,
    key: Vec<u8>,
}

impl MemberPath {
    fn parse(
        bytes: &[u8],
        directory: bool,
        limits: &ExtractionLimits,
    ) -> Result<Self, ExtractError> {
        if bytes.is_empty() || bytes.len() > limits.max_path_bytes {
            return Err(ExtractError::new(Code::BundleMismatch, ARCHIVE_PATH));
        }
        let body = match bytes.strip_suffix(b"/") {
            Some(body) => {
                if !directory || body.is_empty() || body.ends_with(b"/") {
                    return Err(ExtractError::new(Code::BundleMismatch, ARCHIVE_PATH));
                }
                body
            }
            None => bytes,
        };
        let mut components = Vec::new();
        for component in body.split(|byte| *byte == b'/') {
            if component.is_empty()
                || component == b"."
                || component == b".."
                || component.contains(&0)
                || component.len() > limits.max_component_bytes
            {
                return Err(ExtractError::new(Code::BundleMismatch, ARCHIVE_PATH));
            }
            components.push(component.to_vec());
        }
        if components[0].as_slice() != BUNDLE_ROOT {
            return Err(ExtractError::new(Code::BundleMismatch, ARCHIVE_OUTSIDE));
        }
        let key = key_of(&components);
        Ok(Self { components, key })
    }

    fn parent(&self) -> &[Vec<u8>] {
        &self.components[..self.components.len() - 1]
    }

    fn name(&self) -> &[u8] {
        &self.components[self.components.len() - 1]
    }
}

/// ASCII-lowercased path key over components below the root.
fn key_of(components: &[Vec<u8>]) -> Vec<u8> {
    let mut key = Vec::new();
    for (index, component) in components.iter().enumerate() {
        if index > 0 {
            key.push(b'/');
        }
        key.extend(component.iter().map(|byte| byte.to_ascii_lowercase()));
    }
    key
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
enum MemberKind {
    Directory,
    File,
    Symlink,
}

/// One created link, kept with the directory it was created in so the complete
/// tree can be rechecked without reopening a path.
struct LinkEntry {
    parent: Vec<Vec<u8>>,
    target: Vec<u8>,
}

struct ExtractState<'a> {
    limits: &'a ExtractionLimits,
    exceeded: Arc<AtomicBool>,
    root: Option<File>,
    tree: TreeDigest,
    seen: HashMap<Vec<u8>, MemberKind>,
    links: HashMap<Vec<u8>, LinkEntry>,
    directory_modes: Vec<(Vec<Vec<u8>>, u32)>,
    pending_pax: Option<PaxFields>,
    link_bytes: u64,
    records: usize,
    entries: usize,
    bytes: u64,
}

impl<'a> ExtractState<'a> {
    fn new(limits: &'a ExtractionLimits, exceeded: Arc<AtomicBool>) -> Self {
        Self {
            limits,
            exceeded,
            root: None,
            tree: TreeDigest::default(),
            seen: HashMap::new(),
            links: HashMap::new(),
            directory_modes: Vec::new(),
            pending_pax: None,
            link_bytes: 0,
            records: 0,
            entries: 0,
            bytes: 0,
        }
    }

    fn accept_record<R: Read>(
        &mut self,
        staging: &File,
        record: &mut tar::Entry<'_, R>,
    ) -> Result<(), ExtractError> {
        if self.records >= self.limits.max_entries {
            return Err(ExtractError::new(Code::TooLarge, ARCHIVE_LIMIT));
        }
        self.records += 1;

        let entry_type = record.header().entry_type();
        if entry_type == tar::EntryType::XHeader {
            if self.pending_pax.is_some() {
                return Err(ExtractError::new(Code::BundleMismatch, ARCHIVE_EXTENSION));
            }
            let size = record.size();
            if size > self.limits.max_pax_bytes {
                return Err(ExtractError::new(Code::TooLarge, ARCHIVE_LIMIT));
            }
            let mut data = vec![0_u8; size as usize];
            read_exact(record, &mut data, &self.exceeded)?;
            self.pending_pax = Some(parse_pax(&data, self.limits)?);
            return Ok(());
        }
        if matches!(
            entry_type,
            tar::EntryType::XGlobalHeader
                | tar::EntryType::GNULongName
                | tar::EntryType::GNULongLink
                | tar::EntryType::GNUSparse
                | tar::EntryType::Link
                | tar::EntryType::Char
                | tar::EntryType::Block
                | tar::EntryType::Fifo
                | tar::EntryType::Continuous
                | tar::EntryType::__Nonexhaustive(_)
        ) {
            return Err(ExtractError::new(Code::BundleMismatch, ARCHIVE_TYPE));
        }
        let (directory, kind) = match entry_type {
            tar::EntryType::Regular => (false, MemberKind::File),
            tar::EntryType::Directory => (true, MemberKind::Directory),
            tar::EntryType::Symlink => (false, MemberKind::Symlink),
            _ => return Err(ExtractError::new(Code::BundleMismatch, ARCHIVE_TYPE)),
        };
        let fields = self.pending_pax.take().unwrap_or_default();
        let size = record.size();
        if kind != MemberKind::File && size != 0 {
            return Err(ExtractError::new(Code::BundleMismatch, ARCHIVE_EXTENSION));
        }
        if kind != MemberKind::Symlink && fields.linkpath.is_some() {
            // A link target on a file or directory record would be read as a
            // real link by another parser; this extractor refuses the ambiguity.
            return Err(ExtractError::new(Code::BundleMismatch, ARCHIVE_EXTENSION));
        }
        if kind == MemberKind::File
            && (size > self.limits.max_file_bytes
                || size > self.limits.max_bundle_bytes
                || self
                    .bytes
                    .checked_add(size)
                    .is_none_or(|total| total > self.limits.max_bundle_bytes))
        {
            return Err(ExtractError::new(Code::TooLarge, ARCHIVE_FILE_TOO_LARGE));
        }
        let mode = record
            .header()
            .mode()
            .map_err(|_| ExtractError::new(Code::BundleMismatch, ARCHIVE_MODE))?;
        if (kind == MemberKind::File || kind == MemberKind::Directory) && mode & !0o777 != 0 {
            return Err(ExtractError::new(Code::BundleMismatch, ARCHIVE_MODE));
        }

        let path_bytes = fields
            .path
            .as_deref()
            .map_or_else(|| record.path_bytes().into_owned(), |path| path.to_vec());
        let path = MemberPath::parse(&path_bytes, directory, self.limits)?;
        if path.components.len() == 1 {
            if kind != MemberKind::Directory {
                return Err(ExtractError::new(
                    Code::BundleMismatch,
                    ARCHIVE_ROOT_INVALID,
                ));
            }
            // The producer writes the root first; requiring it here means a
            // root after any member is not this producer's archive.
            if self.entries != 0 || self.seen.contains_key(&path.key) {
                return Err(ExtractError::new(Code::BundleMismatch, ARCHIVE_DUPLICATE));
            }
            make_directory(staging, path.name()).map_err(io_error)?;
            self.root = Some(open_directory(staging, path.name()).map_err(io_error)?);
            self.tree.add(&path_bytes, b'd', mode, b"");
            self.seen.insert(path.key, MemberKind::Directory);
            self.directory_modes.push((path.components, mode));
            self.entries += 1;
            return Ok(());
        }
        let Some(root) = &self.root else {
            return Err(ExtractError::new(Code::BundleMismatch, ARCHIVE_PARENT));
        };
        // Every ancestor must already be a real directory created from an
        // earlier member. This both pins producer ordering and refuses a child
        // below a symlink, duplicate or file.
        for depth in 1..path.components.len() {
            let key = key_of(&path.components[..depth]);
            if self.seen.get(&key) != Some(&MemberKind::Directory) {
                return Err(ExtractError::new(Code::BundleMismatch, ARCHIVE_PARENT));
            }
        }
        if self.seen.contains_key(&path.key) {
            return Err(ExtractError::new(Code::BundleMismatch, ARCHIVE_DUPLICATE));
        }

        let parent = open_relative_directory(root, &path.parent()[1..]).map_err(io_error)?;
        let name = path.name();
        match kind {
            MemberKind::Directory => {
                make_directory(&parent, name).map_err(map_create_error)?;
                self.tree.add(&path_bytes, b'd', mode, b"");
                self.seen.insert(path.key, MemberKind::Directory);
                self.directory_modes.push((path.components, mode));
            }
            MemberKind::File => {
                let digest = copy_file(&parent, name, record, size, mode, &self.exceeded)?;
                self.tree.add(&path_bytes, b'f', mode, digest.as_bytes());
                self.bytes += size;
                self.seen.insert(path.key, MemberKind::File);
            }
            MemberKind::Symlink => {
                let target = fields.linkpath.or_else(|| {
                    record
                        .header()
                        .link_name_bytes()
                        .map(|target| target.into_owned())
                });
                let target = target
                    .ok_or_else(|| ExtractError::new(Code::BundleMismatch, ARCHIVE_LINK_INVALID))?;
                self.link_bytes = self
                    .link_bytes
                    .checked_add(target.len() as u64)
                    .ok_or_else(|| ExtractError::new(Code::TooLarge, ARCHIVE_LIMIT))?;
                if self.link_bytes > self.limits.max_bundle_bytes {
                    return Err(ExtractError::new(Code::TooLarge, ARCHIVE_LIMIT));
                }
                self.validate_link_target(path.parent(), &target)?;
                make_symlink(&parent, name, &target).map_err(map_create_error)?;
                self.tree.add(&path_bytes, b'l', 0, &target);
                self.links.insert(
                    path.key.clone(),
                    LinkEntry {
                        parent: path.parent().to_vec(),
                        target,
                    },
                );
                self.seen.insert(path.key, MemberKind::Symlink);
            }
        }
        self.entries += 1;
        Ok(())
    }

    /// Resolve a link target against every link currently recorded, so a `..`
    /// cannot leave `Sluice.app` either directly or through a chain of
    /// in-bundle links. Resolution starts in `parent`, matching the kernel, and
    /// the bundle root is a floor: `..` may name the root but never the staging
    /// directory above it. During streaming this sees only earlier links; the
    /// complete set is applied again by [`Self::recheck_links`].
    fn validate_link_target(&self, parent: &[Vec<u8>], target: &[u8]) -> Result<(), ExtractError> {
        if target.is_empty()
            || target.len() > self.limits.max_link_bytes
            || target.contains(&0)
            || target.starts_with(b"/")
        {
            return Err(ExtractError::new(
                Code::BundleMismatch,
                ARCHIVE_LINK_INVALID,
            ));
        }
        let mut position = parent.to_vec();
        let mut work: VecDeque<Vec<u8>> = target
            .split(|byte| *byte == b'/')
            .map(<[u8]>::to_vec)
            .collect();
        let mut hops = 0;
        while let Some(component) = work.pop_front() {
            match component.as_slice() {
                b"" => {
                    return Err(ExtractError::new(
                        Code::BundleMismatch,
                        ARCHIVE_LINK_INVALID,
                    ))
                }
                b"." => {}
                b".." => {
                    // `position[0]` is the bundle root and must survive, so a
                    // link cannot resolve into the staging parent.
                    if position.len() <= 1 {
                        return Err(ExtractError::new(Code::BundleMismatch, ARCHIVE_LINK));
                    }
                    position.pop();
                }
                _ => {
                    if component.len() > self.limits.max_component_bytes {
                        return Err(ExtractError::new(
                            Code::BundleMismatch,
                            ARCHIVE_LINK_INVALID,
                        ));
                    }
                    position.push(component);
                    if position.len() > MAX_RESOLVED_COMPONENTS {
                        return Err(ExtractError::new(Code::BundleMismatch, ARCHIVE_LINK));
                    }
                    let key = key_of(&position);
                    if let Some(followed) = self.links.get(&key) {
                        hops += 1;
                        if hops > LINK_HOPS {
                            return Err(ExtractError::new(Code::BundleMismatch, ARCHIVE_LINK));
                        }
                        position.pop();
                        for component in followed.target.split(|byte| *byte == b'/').rev() {
                            work.push_front(component.to_vec());
                        }
                    }
                }
            }
        }
        Ok(())
    }

    /// A target validated only against earlier links can change depth when a
    /// later member turns one of its components into a symlink. Re-resolve
    /// every link now that the complete tree is known; the lowercase keys make
    /// this match the case-insensitive aliases an APFS volume resolves.
    fn recheck_links(&self) -> Result<(), ExtractError> {
        for link in self.links.values() {
            self.validate_link_target(&link.parent, &link.target)?;
        }
        Ok(())
    }

    /// Resolve every link again through the descriptors of the extracted tree
    /// itself. This uses the volume's real case folding and normalization
    /// rules, so a target that only aliases a later symlink on this filesystem
    /// is followed exactly as the kernel will follow it. The producer modes
    /// have not been applied yet, so every created directory is still openable.
    fn recheck_links_on_filesystem(&self, root: &File) -> Result<(), ExtractError> {
        for link in self.links.values() {
            self.recheck_link_on_filesystem(root, link)?;
        }
        Ok(())
    }

    fn recheck_link_on_filesystem(
        &self,
        root: &File,
        link: &LinkEntry,
    ) -> Result<(), ExtractError> {
        let mut directories = vec![root.try_clone().map_err(io_error)?];
        for component in &link.parent[1..] {
            let parent = directories.last().expect("bundle root is always present");
            let opened = open_directory(parent, component).map_err(io_error)?;
            directories.push(opened);
        }

        let mut work: VecDeque<Vec<u8>> = link
            .target
            .split(|byte| *byte == b'/')
            .map(<[u8]>::to_vec)
            .collect();
        let mut hops = 0;
        let mut steps = 0;
        let step_limit = MAX_RESOLVED_COMPONENTS.saturating_mul(LINK_HOPS + 1);
        while let Some(component) = work.pop_front() {
            steps += 1;
            if steps > step_limit {
                return Err(ExtractError::new(Code::BundleMismatch, ARCHIVE_LINK));
            }
            match component.as_slice() {
                b"" => {
                    return Err(ExtractError::new(
                        Code::BundleMismatch,
                        ARCHIVE_LINK_INVALID,
                    ))
                }
                b"." => {}
                b".." => {
                    if directories.len() <= 1 {
                        return Err(ExtractError::new(Code::BundleMismatch, ARCHIVE_LINK));
                    }
                    directories.pop();
                }
                _ => {
                    if component.len() > self.limits.max_component_bytes {
                        return Err(ExtractError::new(
                            Code::BundleMismatch,
                            ARCHIVE_LINK_INVALID,
                        ));
                    }
                    let name = c_name(&component).map_err(|_| {
                        ExtractError::new(Code::BundleMismatch, ARCHIVE_LINK_INVALID)
                    })?;
                    let mut stat: libc::stat = unsafe { std::mem::zeroed() };
                    let current = directories.last().expect("bundle root is always present");
                    let result = unsafe {
                        libc::fstatat(
                            current.as_raw_fd(),
                            name.as_ptr(),
                            &mut stat,
                            libc::AT_SYMLINK_NOFOLLOW,
                        )
                    };
                    if result != 0 {
                        let error = io::Error::last_os_error();
                        if matches!(
                            error.raw_os_error(),
                            Some(libc::ENOENT) | Some(libc::ENOTDIR)
                        ) {
                            // No later component can resolve; the lexical check
                            // above proved this incomplete path stays in-bundle.
                            return Ok(());
                        }
                        return Err(ExtractError::new(
                            Code::BundleMismatch,
                            ARCHIVE_LINK_INVALID,
                        ));
                    }
                    match stat.st_mode & libc::S_IFMT {
                        libc::S_IFLNK => {
                            hops += 1;
                            if hops > LINK_HOPS {
                                return Err(ExtractError::new(Code::BundleMismatch, ARCHIVE_LINK));
                            }
                            let mut target =
                                vec![0_u8; self.limits.max_link_bytes.saturating_add(1)];
                            let read = unsafe {
                                libc::readlinkat(
                                    current.as_raw_fd(),
                                    name.as_ptr(),
                                    target.as_mut_ptr().cast(),
                                    target.len(),
                                )
                            };
                            if read < 0 {
                                return Err(ExtractError::new(
                                    Code::BundleMismatch,
                                    ARCHIVE_LINK_INVALID,
                                ));
                            }
                            let read = read as usize;
                            if read == 0 || read > self.limits.max_link_bytes {
                                return Err(ExtractError::new(
                                    Code::BundleMismatch,
                                    ARCHIVE_LINK_INVALID,
                                ));
                            }
                            target.truncate(read);
                            if target.starts_with(b"/")
                                || target.contains(&0)
                                || target.split(|byte| *byte == b'/').any(<[u8]>::is_empty)
                            {
                                return Err(ExtractError::new(
                                    Code::BundleMismatch,
                                    ARCHIVE_LINK_INVALID,
                                ));
                            }
                            for component in target.split(|byte| *byte == b'/').rev() {
                                work.push_front(component.to_vec());
                            }
                        }
                        libc::S_IFDIR => {
                            let opened = open_directory(current, &component).map_err(io_error)?;
                            directories.push(opened);
                        }
                        _ => {
                            // A non-directory cannot be an intermediate
                            // component; as a final component it is an ordinary
                            // in-bundle file.
                            return Ok(());
                        }
                    }
                }
            }
        }
        Ok(())
    }

    /// Apply producer modes after every member exists. Deepest directories come
    /// first so opening a child never depends on a parent that was already made
    /// read-only. Each directory is reopened with `O_NOFOLLOW` and matched to
    /// the exact components recorded from the archive.
    fn finish(&mut self) -> Result<(), ExtractError> {
        if self.pending_pax.is_some() {
            return Err(ExtractError::new(Code::BundleMismatch, ARCHIVE_EXTENSION));
        }
        let Some(root) = &self.root else {
            return Err(ExtractError::new(
                Code::BundleMismatch,
                ARCHIVE_ROOT_MISSING,
            ));
        };
        // The descriptor walk follows the same names, case folding and
        // normalization the kernel will use; the complete-map check below also
        // covers a case-sensitive staging volume, where an alias cannot be
        // followed on disk but would still be a different tree elsewhere.
        self.recheck_links_on_filesystem(root)?;
        self.recheck_links()?;
        self.directory_modes
            .sort_by(|left, right| right.0.len().cmp(&left.0.len()));
        for (components, mode) in std::mem::take(&mut self.directory_modes) {
            let opened = open_relative_directory(root, &components[1..]).map_err(io_error)?;
            let result = unsafe { libc::fchmod(opened.as_raw_fd(), mode as libc::mode_t) };
            if result != 0 {
                return Err(io_error(io::Error::last_os_error()));
            }
        }
        Ok(())
    }
}

/// Parse one local PAX record list. Only fields that change member meaning are
/// kept; `size` would make the stream layout depend on the extension and is
/// refused. Unknown keys are refused instead of silently ignored.
fn parse_pax(data: &[u8], limits: &ExtractionLimits) -> Result<PaxFields, ExtractError> {
    let mut fields = PaxFields::default();
    let mut position = 0usize;
    while position < data.len() {
        let remainder = &data[position..];
        let space = remainder
            .iter()
            .position(|byte| *byte == b' ')
            .ok_or_else(|| ExtractError::new(Code::BundleMismatch, ARCHIVE_EXTENSION))?;
        let digits = &remainder[..space];
        if digits.is_empty() || digits.len() > 18 || !digits.iter().all(u8::is_ascii_digit) {
            return Err(ExtractError::new(Code::BundleMismatch, ARCHIVE_EXTENSION));
        }
        let length: usize = std::str::from_utf8(digits)
            .ok()
            .and_then(|digits| digits.parse().ok())
            .ok_or_else(|| ExtractError::new(Code::BundleMismatch, ARCHIVE_EXTENSION))?;
        if length <= space + 2 || length > remainder.len() {
            return Err(ExtractError::new(Code::BundleMismatch, ARCHIVE_EXTENSION));
        }
        let record = &remainder[..length];
        let body = &record[space + 1..length - 1];
        if record[length - 1] != b'\n' {
            return Err(ExtractError::new(Code::BundleMismatch, ARCHIVE_EXTENSION));
        }
        let equals = body
            .iter()
            .position(|byte| *byte == b'=')
            .ok_or_else(|| ExtractError::new(Code::BundleMismatch, ARCHIVE_EXTENSION))?;
        let key = &body[..equals];
        let value = &body[equals + 1..];
        match key {
            b"path" => {
                if fields.path.replace(value.to_vec()).is_some() {
                    return Err(ExtractError::new(Code::BundleMismatch, ARCHIVE_EXTENSION));
                }
            }
            b"linkpath" => {
                if fields.linkpath.replace(value.to_vec()).is_some() {
                    return Err(ExtractError::new(Code::BundleMismatch, ARCHIVE_EXTENSION));
                }
            }
            // The producer emits `mtime`; these carry no path, size or type
            // meaning and are not applied to the staged tree.
            b"mtime" | b"atime" | b"ctime" | b"uid" | b"gid" | b"uname" | b"gname" | b"comment"
            | b"charset" | b"hdrcharset" => {}
            b"size" => return Err(ExtractError::new(Code::BundleMismatch, ARCHIVE_EXTENSION)),
            _ => return Err(ExtractError::new(Code::BundleMismatch, ARCHIVE_EXTENSION)),
        }
        if let Some(path) = &fields.path {
            if path.len() > limits.max_path_bytes {
                return Err(ExtractError::new(Code::BundleMismatch, ARCHIVE_PATH));
            }
        }
        if let Some(link) = &fields.linkpath {
            if link.len() > limits.max_link_bytes {
                return Err(ExtractError::new(
                    Code::BundleMismatch,
                    ARCHIVE_LINK_INVALID,
                ));
            }
        }
        position += length;
    }
    Ok(fields)
}

fn copy_file(
    parent: &File,
    name: &[u8],
    entry: &mut tar::Entry<'_, impl Read>,
    size: u64,
    mode: u32,
    exceeded: &AtomicBool,
) -> Result<String, ExtractError> {
    let file = create_file(parent, name).map_err(map_create_error)?;
    let mut remaining = size;
    let mut failure = None;
    let mut read_and_write = |buffer: &mut [u8]| -> Result<usize, ExtractError> {
        if remaining == 0 {
            return Ok(0);
        }
        let want = remaining.min(buffer.len() as u64) as usize;
        let read = entry
            .read(&mut buffer[..want])
            .map_err(|error| input_error(&error, exceeded))?;
        if read == 0 {
            return Err(ExtractError::new(Code::BundleMismatch, ARCHIVE_TRUNCATED));
        }
        write_all(&file, &buffer[..read])?;
        remaining -= read as u64;
        Ok(read)
    };
    let digest = sha256_reader(ReadWith(|buffer: &mut [u8]| {
        read_and_write(buffer).map_err(|error| {
            failure = Some(error);
            io::Error::other(error)
        })
    }))
    .map_err(|error| failure.unwrap_or_else(|| io_error(error)))?;
    let result = unsafe { libc::fchmod(file.as_raw_fd(), mode as libc::mode_t) };
    if result != 0 {
        return Err(io_error(io::Error::last_os_error()));
    }
    Ok(digest)
}

struct ReadWith<F>(F);

impl<F: FnMut(&mut [u8]) -> io::Result<usize>> Read for ReadWith<F> {
    fn read(&mut self, buffer: &mut [u8]) -> io::Result<usize> {
        (self.0)(buffer)
    }
}

fn read_exact(
    entry: &mut tar::Entry<'_, impl Read>,
    data: &mut [u8],
    exceeded: &AtomicBool,
) -> Result<(), ExtractError> {
    let mut filled = 0;
    while filled < data.len() {
        match entry.read(&mut data[filled..]) {
            Ok(0) => return Err(ExtractError::new(Code::BundleMismatch, ARCHIVE_TRUNCATED)),
            Ok(read) => filled += read,
            Err(error) => {
                if exceeded.load(Ordering::Relaxed) {
                    return Err(ExtractError::new(Code::TooLarge, ARCHIVE_LIMIT));
                }
                return Err(input_error(&error, exceeded));
            }
        }
    }
    Ok(())
}

fn open_relative_directory(base: &File, components: &[Vec<u8>]) -> io::Result<File> {
    let mut current = base.try_clone()?;
    for component in components {
        current = open_directory(&current, component)?;
    }
    Ok(current)
}

fn open_directory(parent: &File, name: &[u8]) -> io::Result<File> {
    let name = c_name(name)?;
    let descriptor = unsafe {
        libc::openat(
            parent.as_raw_fd(),
            name.as_ptr(),
            libc::O_RDONLY | libc::O_DIRECTORY | libc::O_NOFOLLOW | libc::O_CLOEXEC,
        )
    };
    if descriptor < 0 {
        return Err(io::Error::last_os_error());
    }
    Ok(unsafe { File::from_raw_fd(descriptor) })
}

fn create_file(parent: &File, name: &[u8]) -> io::Result<File> {
    let name = c_name(name)?;
    let descriptor = unsafe {
        libc::openat(
            parent.as_raw_fd(),
            name.as_ptr(),
            libc::O_WRONLY | libc::O_CREAT | libc::O_EXCL | libc::O_NOFOLLOW | libc::O_CLOEXEC,
            0o600,
        )
    };
    if descriptor < 0 {
        return Err(io::Error::last_os_error());
    }
    Ok(unsafe { File::from_raw_fd(descriptor) })
}

fn make_directory(parent: &File, name: &[u8]) -> io::Result<()> {
    let name = c_name(name)?;
    if unsafe { libc::mkdirat(parent.as_raw_fd(), name.as_ptr(), 0o700) } == 0 {
        Ok(())
    } else {
        Err(io::Error::last_os_error())
    }
}

fn make_symlink(parent: &File, name: &[u8], target: &[u8]) -> io::Result<()> {
    let name = c_name(name)?;
    let target = c_name(target)?;
    if unsafe { libc::symlinkat(target.as_ptr(), parent.as_raw_fd(), name.as_ptr()) } == 0 {
        Ok(())
    } else {
        Err(io::Error::last_os_error())
    }
}

fn c_name(name: &[u8]) -> io::Result<CString> {
    CString::new(name).map_err(|_| io::Error::from(io::ErrorKind::InvalidInput))
}

fn write_all(mut file: &File, mut bytes: &[u8]) -> Result<(), ExtractError> {
    while !bytes.is_empty() {
        match file.write(bytes) {
            Ok(0) => return Err(ExtractError::new(Code::Io, STAGING_IO)),
            Ok(written) => bytes = &bytes[written..],
            Err(error) if error.kind() == io::ErrorKind::Interrupted => {}
            Err(_) => return Err(ExtractError::new(Code::Io, STAGING_IO)),
        }
    }
    Ok(())
}

fn map_create_error(error: io::Error) -> ExtractError {
    if error.kind() == io::ErrorKind::AlreadyExists {
        ExtractError::new(Code::BundleMismatch, ARCHIVE_DUPLICATE)
    } else {
        io_error(error)
    }
}

fn io_error(_error: io::Error) -> ExtractError {
    ExtractError::new(Code::Io, STAGING_IO)
}

/// Errors while reading the decompressed stream are either the explicit size
/// bound or malformed input; both are distinguished from local write failures.
fn input_error(error: &io::Error, exceeded: &AtomicBool) -> ExtractError {
    if exceeded.load(Ordering::Relaxed) {
        return ExtractError::new(Code::TooLarge, ARCHIVE_LIMIT);
    }
    let _ = error;
    ExtractError::new(Code::BundleMismatch, ARCHIVE_FORMAT)
}

/// After the last member the tar reader stops at the first zero header.
/// Producer writers may leave zero record padding; anything non-zero is data
/// after the archive end and is refused. The bounded decompressed reader also
/// proves a gzip bomb cannot run past the bundle limit, and the final raw read
/// refuses bytes after the gzip data.
fn drain_trailer(
    mut reader: BoundedReader<MultiGzDecoder<BufReader<File>>>,
    limits: &ExtractionLimits,
) -> Result<(), ExtractError> {
    let mut padding = 0_u64;
    let mut buffer = [0_u8; READ_CHUNK_BYTES];
    loop {
        let read = match reader.read(&mut buffer) {
            Ok(0) => break,
            Ok(read) => read,
            Err(error) => return Err(input_error(&error, &reader.exceeded)),
        };
        padding = padding
            .checked_add(read as u64)
            .ok_or_else(|| ExtractError::new(Code::TooLarge, ARCHIVE_LIMIT))?;
        if padding > limits.max_padding_bytes {
            return Err(ExtractError::new(Code::TooLarge, ARCHIVE_LIMIT));
        }
        if buffer[..read].iter().any(|byte| *byte != 0) {
            return Err(ExtractError::new(Code::BundleMismatch, ARCHIVE_TAIL));
        }
    }
    let mut raw = reader.into_inner().into_inner();
    if !raw
        .fill_buf()
        .map_err(|_| ExtractError::new(Code::BundleMismatch, ARCHIVE_TAIL))?
        .is_empty()
    {
        return Err(ExtractError::new(Code::BundleMismatch, ARCHIVE_TAIL));
    }
    let mut tail = [0_u8; 1];
    match raw.read(&mut tail) {
        Ok(0) => Ok(()),
        Ok(_) => Err(ExtractError::new(Code::BundleMismatch, ARCHIVE_TAIL)),
        Err(_) => Err(ExtractError::new(Code::BundleMismatch, ARCHIVE_FORMAT)),
    }
}

/// Decompressed byte ceiling with a sticky "exceeded" fact. Returning an error
/// as soon as the bound is crossed prevents a gzip bomb from filling the
/// staging volume; the fact survives through tar's own error wrapping.
struct BoundedReader<R> {
    inner: R,
    remaining: u64,
    exceeded: Arc<AtomicBool>,
}

impl<R: Read> Read for BoundedReader<R> {
    fn read(&mut self, buffer: &mut [u8]) -> io::Result<usize> {
        if self.remaining == 0 {
            let mut probe = [0_u8; 1];
            return match self.inner.read(&mut probe)? {
                0 => Ok(0),
                _ => {
                    self.exceeded.store(true, Ordering::Relaxed);
                    Err(io::Error::new(
                        io::ErrorKind::InvalidData,
                        "decompressed bundle exceeds its bound",
                    ))
                }
            };
        }
        let want = buffer.len().min(self.remaining as usize);
        let read = self.inner.read(&mut buffer[..want])?;
        self.remaining -= read as u64;
        Ok(read)
    }
}

impl<R> BoundedReader<R> {
    fn into_inner(self) -> R {
        self.inner
    }
}

/// Remove every entry below one already-opened directory. Traversal uses
/// `openat`/`unlinkat` on the bound descriptors and never follows a symlink;
/// entries are unlinked by name under the directory that actually contains
/// them, so no ambient path can redirect removal at another tree. Failures are
/// best-effort: this runs during `Drop`, where no error can be reported.
fn remove_tree_contents(directory: &File) -> io::Result<()> {
    // Restore owner search/write before listing and unlinking. A producer
    // mode of `0o000` cannot strand the subtree because the descriptor is
    // already open.
    let _ = unsafe { libc::fchmod(directory.as_raw_fd(), 0o700) };
    for name in read_directory_names(directory, usize::MAX)? {
        remove_tree_entry(directory, &name);
    }
    Ok(())
}

fn remove_tree_entry(parent: &File, name: &[u8]) {
    let Ok(name_c) = c_name(name) else {
        return;
    };
    let mut stat: libc::stat = unsafe { std::mem::zeroed() };
    let result = unsafe {
        libc::fstatat(
            parent.as_raw_fd(),
            name_c.as_ptr(),
            &mut stat,
            libc::AT_SYMLINK_NOFOLLOW,
        )
    };
    if result != 0 {
        return;
    }
    if stat.st_mode & libc::S_IFMT == libc::S_IFDIR {
        let mut opened = open_directory(parent, name).ok();
        if opened.is_none() {
            // Directory modes from the producer can deny opening even to the
            // owner. The parent is private and the entry was just proven to be
            // a real directory, so widening it by name is safe and lets the
            // descriptor walk continue.
            let _ = unsafe { libc::fchmodat(parent.as_raw_fd(), name_c.as_ptr(), 0o700, 0) };
            opened = open_directory(parent, name).ok();
        }
        if let Some(directory) = opened {
            let _ = remove_tree_contents(&directory);
            drop(directory);
            unsafe {
                libc::unlinkat(parent.as_raw_fd(), name_c.as_ptr(), libc::AT_REMOVEDIR);
            }
            return;
        }
    }
    unsafe {
        libc::unlinkat(parent.as_raw_fd(), name_c.as_ptr(), 0);
    }
}

/// Snapshot one directory's entry names through a duplicate descriptor, so the
/// same directory can be mutated while the names are processed.
fn read_directory_names(directory: &File, limit: usize) -> io::Result<Vec<Vec<u8>>> {
    let duplicate = unsafe { libc::dup(directory.as_raw_fd()) };
    if duplicate < 0 {
        return Err(io::Error::last_os_error());
    }
    let stream = unsafe { libc::fdopendir(duplicate) };
    if stream.is_null() {
        unsafe {
            libc::close(duplicate);
        }
        return Err(io::Error::last_os_error());
    }
    let mut names = Vec::new();
    loop {
        apple_acl::clear_errno();
        let entry = unsafe { libc::readdir(stream) };
        if entry.is_null() {
            let errno = apple_acl::errno();
            unsafe { libc::closedir(stream) };
            return if errno == 0 {
                Ok(names)
            } else {
                Err(io::Error::from_raw_os_error(errno))
            };
        }
        let name = unsafe { CStr::from_ptr((*entry).d_name.as_ptr()) }.to_bytes();
        if name != b"." && name != b".." {
            if names.len() == limit {
                unsafe { libc::closedir(stream) };
                return Err(io::Error::from(io::ErrorKind::InvalidData));
            }
            names.push(name.to_vec());
        }
    }
}
