//! Private macOS directory-exchange primitive and the reviewed native install
//! entry for the future client updater.
//!
//! This module is deliberately not declared in `main.rs`: it exposes no Tauri
//! command, IPC, launcher or WebView entry and is compiled only by the
//! dedicated install and preparation fixture targets. [`install_prepared_update`]
//! is the only production composition: it consumes the typed candidate from
//! `update::prepare` and authenticates the currently installed App itself, so a
//! later native caller cannot hand the real exchange arbitrary identities.
//!
//! Scope: two real, non-symlink, owner-controlled directories that are sibling
//! names in one absolute, user-owned parent directory on the same volume. The
//! operation is one Apple `renameatx_np(RENAME_SWAP)`: no copy, delete-and-
//! recreate, retry or privilege escalation. On success the old App remains
//! under the caller's staged name and the candidate occupies the installed
//! name, both verified by identity afterwards.
//!
//! Both target names and the final parent are opened with `O_NOFOLLOW` and
//! must carry a safe mode plus an inspectable extended ACL: no group/other
//! write bit and no allow entry that grants write authority to another
//! principal. An ACL that cannot be read is treated as unsafe. Every component
//! of the absolute parent path must be root-owned or owned by this user, not
//! group/other writable, and carry no write-granting ACL, so a writable
//! ancestor cannot silently replace the directory the exchange is bound to.
//!
//! [`install_app`] is the fixture entry for the primitive. The supported
//! installed locations are the exact canonical `/Applications`
//! (root-owned, group `wheel`/`admin`) and the current user's own
//! `$HOME/Applications` (owner-only mutation). [`supported_install_location`]
//! is the pure policy for those two locations; the exchange revalidates both
//! parents, both entries, both absolute paths and the policy before and after
//! the syscall. The old App is left under the staged name for the caller to
//! preserve as the backup.
//!
//! The exchange receipt is built only after both parent directories have been
//! synced and both names re-observed through the bound descriptors, so a
//! receipt never reports an identity that no longer exists on disk.

#![cfg(target_os = "macos")]

use super::{
    bundle::{
        self, BundleError, ExpectedBundle, ExpectedInstalled, InstalledApp, Runner, SystemRunner,
        VerifiedApp,
    },
    github::{ReleaseTarget, Version},
    prepare::PreparedUpdate,
};
use crate::error::Code;
use libc::{c_char, c_int, c_uint};
use std::{
    ffi::{CString, OsStr, OsString},
    fmt,
    fs::{self, File},
    io,
    os::{
        fd::{AsRawFd, FromRawFd},
        unix::{ffi::OsStrExt, fs::MetadataExt},
    },
    path::{Component, Path, PathBuf},
};

/// Apple extended-ACL calls. `libc` 0.2 exposes no `acl_*` bindings, so the
/// opaque handles and the read-only subset this primitive needs are declared
/// here. Their declarations match `<sys/acl.h>`.
mod apple_acl {
    use libc::{c_int, c_void};

    pub(super) const ACL_TYPE_EXTENDED: c_int = 0x0000_0100;
    pub(super) const ACL_FIRST_ENTRY: c_int = 0;
    pub(super) const ACL_NEXT_ENTRY: c_int = -1;
    pub(super) const ACL_EXTENDED_ALLOW: c_int = 1;
    pub(super) const ACL_EXTENDED_DENY: c_int = 2;

    /// Directory permissions that let another principal add, replace or
    /// remove entries, rewrite metadata, or take the object over: write_data/
    /// add_file, delete, append_data/add_subdirectory, delete_child,
    /// write_attributes, write_extattributes, write_security, change_owner.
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

/// Whether the directory behind this opened descriptor has no extended ACL,
/// or only entries that cannot grant another principal write authority.
///
/// A missing ACL is reported by `acl_get_fd_np` as `NULL` with `ENOENT`; any
/// other error means the ACL could not be established, so it fails closed.
/// Allow entries are not qualified by principal: refusing any allow entry with
/// a write bit keeps the check independent of group membership and is harmless
/// because the caller owns the directory, or — for the system
/// `/Applications` directory — only root and an administrative group may write it.
fn acl_is_safe(directory: &File) -> bool {
    // Clear errno first: the ACL calls do not promise to set it on failure, and
    // a stale value must not read as the benign "no extended ACL" result.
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
            apple_acl::ACL_EXTENDED_ALLOW if mask & apple_acl::ACL_WRITE_MASK == 0 => {}
            _ => return false,
        }
        entry_id = apple_acl::ACL_NEXT_ENTRY;
    }
}

/// Identity of one bound directory. Fields are private so callers can only
/// obtain an identity by opening the exact directory they will compare.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub(crate) struct DirectoryIdentity {
    dev: u64,
    ino: u64,
    uid: u32,
    gid: u32,
    mode: u32,
}

impl DirectoryIdentity {
    fn from_stat(stat: &libc::stat) -> Self {
        Self {
            dev: stat.st_dev as u64,
            ino: stat.st_ino,
            uid: stat.st_uid,
            gid: stat.st_gid,
            mode: stat.st_mode as u32,
        }
    }

    fn from_metadata(metadata: &fs::Metadata) -> Self {
        Self {
            dev: metadata.dev(),
            ino: metadata.ino(),
            uid: metadata.uid(),
            gid: metadata.gid(),
            mode: metadata.mode(),
        }
    }

    /// A directory this process owns and that group/other users cannot write.
    /// An extended ACL must still be checked through the opened descriptor.
    fn is_safe_owned_directory(&self) -> bool {
        self.uid == unsafe { libc::getuid() } && self.mode & 0o022 == 0
    }

    /// A directory on the path from `/` to the parent that may not be replaced
    /// behind the caller's back. Root-owned system components are expected;
    /// user-owned components must belong to this process. Group/other writers
    /// are refused even when the directory is sticky.
    fn is_trusted_intermediate(&self) -> bool {
        let uid = unsafe { libc::getuid() };
        (self.uid == 0 || self.uid == uid) && self.mode & 0o022 == 0
    }

    /// Whether both identities name the same directory entry. Two sibling
    /// names can only do so through a case-insensitive alias or an equivalent
    /// filesystem indirection; either would make `RENAME_SWAP` meaningless.
    fn names_same_node(&self, other: &Self) -> bool {
        self.dev == other.dev && self.ino == other.ino
    }

    /// Whether this bound directory is the same device/inode node.
    fn matches_node(&self, node: (u64, u64)) -> bool {
        (self.dev, self.ino) == node
    }

    fn facts(&self) -> DirectoryFacts {
        DirectoryFacts {
            uid: self.uid,
            gid: self.gid,
            mode: self.mode,
        }
    }
}

/// The pure ownership facts of one directory, separated from its identity so
/// the location policy can be exercised without opening anything.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub(crate) struct DirectoryFacts {
    pub(crate) uid: u32,
    pub(crate) gid: u32,
    pub(crate) mode: u32,
}

/// The two canonical parents this updater supports installing into.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub(crate) enum InstallLocation {
    /// `/Applications`, root-owned and administered through `wheel`/`admin`.
    System,
    /// The current user's own `$HOME/Applications`.
    User,
}

/// The one bundle name this updater installs.
pub(crate) const APP_BUNDLE_NAME: &str = "Sluice.app";
/// The canonical system parent. Not configurable: any other absolute path is
/// an unsupported location, not a broader trust decision.
pub(crate) const SYSTEM_APPLICATIONS: &str = "/Applications";
/// The only directory name under the current user's home that this updater
/// installs into.
const USER_APPLICATIONS: &str = "Applications";
/// `wheel` (`gid 0`) and `admin` (`gid 80`) are the two groups a stock macOS
/// grants administrative authority over `/Applications`.
const TRUSTED_SYSTEM_GIDS: [u32; 2] = [0, 80];

/// Whether `applications` is spelled as one of the two supported parents,
/// independent of the directory's current ownership facts.
fn install_location(applications: &Path, home: &Path) -> Option<InstallLocation> {
    if !valid_parent(applications) || !valid_parent(home) {
        return None;
    }
    if applications == Path::new(SYSTEM_APPLICATIONS) {
        return Some(InstallLocation::System);
    }
    (applications == home.join(USER_APPLICATIONS)).then_some(InstallLocation::User)
}

/// Pure location policy: no filesystem access, so the accepted and refused
/// facts can be exercised without creating a root-owned directory.
///
/// The system Applications must be root-owned, must not be world-writable, and may
/// only be group-writable through `wheel` or `admin`: administrative group
/// write authority there is the documented macOS trust decision, not a
/// weakening of the user-owned-directory rule. The user Applications must be
/// owned by the current user and writable only by that user. In both cases the
/// caller still has to establish the ACL facts through the opened descriptor;
/// this function cannot see the ACL.
pub(crate) fn supported_install_location(
    applications: &Path,
    home: &Path,
    facts: DirectoryFacts,
    current_uid: u32,
) -> Option<InstallLocation> {
    if facts.mode & libc::S_IFMT as u32 != libc::S_IFDIR as u32 {
        return None;
    }
    match install_location(applications, home)? {
        InstallLocation::System => {
            let group_write_trusted =
                facts.mode & 0o020 == 0 || TRUSTED_SYSTEM_GIDS.contains(&facts.gid);
            (facts.uid == 0 && group_write_trusted && facts.mode & 0o002 == 0)
                .then_some(InstallLocation::System)
        }
        InstallLocation::User => {
            (facts.uid == current_uid && facts.mode & 0o022 == 0).then_some(InstallLocation::User)
        }
    }
}

/// The current user's canonical home directory, taken from the OS account
/// record rather than from the environment or from caller input. `getpwuid_r`
/// keeps the lookup safe if another thread changes its own credentials.
fn current_home() -> Option<PathBuf> {
    unsafe {
        let mut buffer = vec![0 as libc::c_char; 4096];
        let mut record: libc::passwd = std::mem::zeroed();
        let mut result: *mut libc::passwd = std::ptr::null_mut();
        let status = libc::getpwuid_r(
            libc::getuid(),
            &mut record,
            buffer.as_mut_ptr(),
            buffer.len(),
            &mut result,
        );
        if status != 0 || result.is_null() || record.pw_dir.is_null() {
            return None;
        }
        let bytes = std::ffi::CStr::from_ptr(record.pw_dir).to_bytes();
        let home = PathBuf::from(OsStr::from_bytes(bytes));
        valid_parent(&home).then_some(home)
    }
}

/// Which directory the final path component of a parent walk must be.
#[derive(Clone, Copy)]
enum FinalTrust<'a> {
    /// The single-parent primitive's owner-only directory.
    OwnerOnly,
    /// One of the two supported install locations, with its full ownership
    /// policy applied to the bound identity.
    Install { home: &'a Path },
    /// An independent private staging directory that only this user can enter.
    PrivateStaging,
}

impl FinalTrust<'_> {
    fn accepts(self, path: &Path, identity: &DirectoryIdentity) -> bool {
        match self {
            Self::OwnerOnly => identity.is_safe_owned_directory(),
            Self::Install { home } => {
                supported_install_location(path, home, identity.facts(), unsafe { libc::getuid() })
                    .is_some()
            }
            Self::PrivateStaging => is_private_staging_directory(identity),
        }
    }
}

/// Which ownership policy an entry under a verified parent must satisfy.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
enum EntryTrust {
    /// A candidate or a private-staging directory: this user only.
    CurrentUser,
    /// The installed bundle: root or the current user, depending on location.
    Installed(InstallLocation),
}

impl EntryTrust {
    fn accepts(self, identity: &DirectoryIdentity) -> bool {
        let uid = unsafe { libc::getuid() };
        match self {
            Self::CurrentUser => identity.uid == uid && identity.mode & 0o022 == 0,
            Self::Installed(InstallLocation::System) => {
                (identity.uid == 0 || identity.uid == uid) && identity.mode & 0o022 == 0
            }
            Self::Installed(InstallLocation::User) => {
                identity.uid == uid && identity.mode & 0o022 == 0
            }
        }
    }
}

/// Whether a bound directory is private staging: owned by this user and not
/// readable, writable or searchable by any other principal.
fn is_private_staging_directory(identity: &DirectoryIdentity) -> bool {
    identity.uid == unsafe { libc::getuid() } && identity.mode & 0o077 == 0
}

/// The state of one name under a verified parent directory.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub(crate) enum ObservedEntry {
    Missing,
    NotDirectory,
    /// A real directory that is not acceptable under the entry policy the
    /// observation was made with: a foreign owner where only this user (or
    /// root) may own it, a group/other write bit, or an extended ACL that
    /// grants writes to another principal.
    UnsafeDirectory(DirectoryIdentity),
    Directory(DirectoryIdentity),
    Unreadable,
}

/// Disk facts captured when the operation outcome must be determined from
/// names rather than only from the syscall return value.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub(crate) struct Observation {
    /// The installed parent, or the single parent of a same-directory swap.
    pub(crate) parent: Option<DirectoryIdentity>,
    /// The independent staging parent; only the install exchange binds one.
    pub(crate) staging_parent: Option<DirectoryIdentity>,
    pub(crate) installed: ObservedEntry,
    pub(crate) staged: ObservedEntry,
}

/// Verified result of a completed exchange.
#[derive(Clone, Debug, PartialEq, Eq)]
pub(crate) struct SwapReceipt {
    pub(crate) parent: DirectoryIdentity,
    pub(crate) installed: OsString,
    /// After the exchange this name is the backup holding the old App.
    pub(crate) staged: OsString,
    pub(crate) installed_before: DirectoryIdentity,
    pub(crate) staged_before: DirectoryIdentity,
    /// After the exchange the installed name holds the verified candidate.
    pub(crate) installed_after: DirectoryIdentity,
    /// After the exchange the staged name holds the verified old App.
    pub(crate) staged_after: DirectoryIdentity,
}

/// How sure the implementation is about the two target names after a failure.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub(crate) enum SwapState {
    /// Disk facts match the pre-exchange names; neither target changed.
    NotApplied,
    /// Disk facts prove the exchange happened even though a later step failed.
    Applied,
    /// The return value or changed/unreadable names leave the outcome open.
    Uncertain,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub(crate) enum SwapFailureKind {
    InvalidRequest,
    /// The installed directory is not one of the two supported locations.
    LocationUnsupported,
    /// The two parents are on different volumes, so no exchange can happen.
    NotSameVolume,
    ParentUnavailable,
    ParentUnsafe,
    ParentChanged,
    StagingUnavailable,
    StagingUnsafe,
    StagingChanged,
    EntryUnavailable,
    EntryUnreadable,
    NotDirectory,
    EntryUnsafe,
    EntryChanged,
    Unsupported,
    RenameDenied,
    RenameFailed,
    SyncFailed,
    VerificationFailed,
}

/// Error that carries what can be verified on disk afterwards.
#[derive(Clone, Debug, PartialEq, Eq)]
pub(crate) struct SwapFailure {
    pub(crate) kind: SwapFailureKind,
    pub(crate) state: SwapState,
    /// Boxed because this error is returned by value and an observation now
    /// carries both parents plus both entries.
    pub(crate) observed: Option<Box<Observation>>,
}

/// A request prepared by a caller that has already verified both directory
/// identities, the parent directory and the target signatures through
/// `directory_identity` and other checks outside this primitive.
pub(crate) struct SwapRequest<'a> {
    /// Absolute parent directory that contains both names.
    pub(crate) parent: &'a Path,
    /// Current installed bundle name (single component).
    pub(crate) installed: &'a OsStr,
    /// Staged candidate bundle name (single component). After the swap this
    /// name holds the old App.
    pub(crate) staged: &'a OsStr,
    pub(crate) expected_parent: DirectoryIdentity,
    /// Expected identity of the installed bundle before the swap.
    pub(crate) expected_installed: DirectoryIdentity,
    /// Expected identity of the staged candidate before the swap.
    pub(crate) expected_staged: DirectoryIdentity,
}

/// Observe one already-verified directory without following any symlink
/// component and return its identity.
pub(crate) fn directory_identity(
    parent: &Path,
    name: &OsStr,
) -> Result<DirectoryIdentity, io::Error> {
    if !valid_parent(parent) {
        return Err(io::Error::from(io::ErrorKind::InvalidInput));
    }
    validate_name(name)?;
    let parent = open_parent(parent)?;
    let stat = stat_at(&parent, name)?;
    if stat.st_mode & libc::S_IFMT != libc::S_IFDIR {
        return Err(io::Error::from(io::ErrorKind::NotADirectory));
    }
    Ok(DirectoryIdentity::from_stat(&stat))
}

/// Identity of the parent directory itself, obtained by opening the exact
/// directory the exchange binds. A caller must not derive the parent identity
/// from a stat of one of its children: this is the directory whose name,
/// owner, mode, ACL and path-chain trust the exchange actually depends on.
pub(crate) fn parent_identity(parent: &Path) -> Result<DirectoryIdentity, io::Error> {
    if !valid_parent(parent) {
        return Err(io::Error::from(io::ErrorKind::InvalidInput));
    }
    let opened = open_parent(parent)?;
    metadata_identity(&opened).ok_or_else(|| io::Error::from(io::ErrorKind::NotADirectory))
}

/// Fixture entry for the single-parent exchange primitive. Production installs
/// go through [`install_prepared_update`]; this primitive cannot be reached
/// with caller-built identities from any production module.
#[cfg(test)]
pub(crate) fn swap_directories(request: &SwapRequest<'_>) -> Result<SwapReceipt, SwapFailure> {
    exchange_directories(request, fsync_directory)
}

/// Same exchange, with the parent-directory sync injected so a test can make a
/// post-swap sync failure deterministic without replacing the real rename. The
/// injected step runs after the real exchange and before the post-swap path
/// re-check, so a test can also perturb the path at exactly that moment.
#[cfg(test)]
pub(crate) fn exchange_with_sync(
    request: &SwapRequest<'_>,
    sync_parent: impl FnOnce(&File) -> io::Result<()>,
) -> Result<SwapReceipt, SwapFailure> {
    exchange_directories(request, sync_parent)
}

fn exchange_directories(
    request: &SwapRequest<'_>,
    sync_parent: impl FnOnce(&File) -> io::Result<()>,
) -> Result<SwapReceipt, SwapFailure> {
    let failure =
        |kind: SwapFailureKind, state: SwapState, observed: Option<Observation>| SwapFailure {
            kind,
            state,
            observed: observed.map(Box::new),
        };
    if !valid_parent(request.parent)
        || request.installed == request.staged
        || validate_name(request.installed).is_err()
        || validate_name(request.staged).is_err()
        || !request.expected_parent.is_safe_owned_directory()
        || !request.expected_installed.is_safe_owned_directory()
        || !request.expected_staged.is_safe_owned_directory()
    {
        return Err(failure(
            SwapFailureKind::InvalidRequest,
            SwapState::NotApplied,
            None,
        ));
    }

    let parsed = match open_parent(request.parent) {
        Ok(parent) => parent,
        Err(error) => {
            return Err(failure(
                parent_failure_kind(&error),
                SwapState::NotApplied,
                None,
            ))
        }
    };
    let parent_identity = match metadata_identity(&parsed) {
        Some(identity) if identity == request.expected_parent => identity,
        _ => {
            return Err(failure(
                SwapFailureKind::ParentChanged,
                SwapState::NotApplied,
                None,
            ))
        }
    };

    // Compare both names with the caller's verified identities before touching
    // either of them. Two spellings can resolve to one directory entry on a
    // case-insensitive volume; exchanging a name with itself is never valid.
    let before = observe(&parsed, request.installed, request.staged);
    if names_one_directory(before.installed, before.staged) {
        return Err(failure(
            SwapFailureKind::InvalidRequest,
            SwapState::NotApplied,
            Some(before),
        ));
    }
    check_entry(
        before.installed,
        request.expected_installed,
        SwapFailureKind::EntryUnavailable,
    )
    .map_err(|kind| failure(kind, SwapState::NotApplied, Some(before)))?;
    check_entry(
        before.staged,
        request.expected_staged,
        SwapFailureKind::EntryUnavailable,
    )
    .map_err(|kind| failure(kind, SwapState::NotApplied, Some(before)))?;

    // Re-check the path and both identities immediately before the only
    // mutating call, while keeping every relative operation on the bound
    // parent descriptor.
    if let Err(kind) = path_still_matches(request.parent, &parsed, parent_identity) {
        return Err(failure(kind, SwapState::NotApplied, Some(before)));
    }
    let final_state = observe(&parsed, request.installed, request.staged);
    // Re-check alias identity at the last observation too: the two names must
    // still be distinct entries immediately before the swap.
    if names_one_directory(final_state.installed, final_state.staged) {
        return Err(failure(
            SwapFailureKind::InvalidRequest,
            SwapState::NotApplied,
            Some(final_state),
        ));
    }
    check_entry(
        final_state.installed,
        request.expected_installed,
        SwapFailureKind::EntryUnavailable,
    )
    .map_err(|kind| failure(kind, SwapState::NotApplied, Some(final_state)))?;
    check_entry(
        final_state.staged,
        request.expected_staged,
        SwapFailureKind::EntryUnavailable,
    )
    .map_err(|kind| failure(kind, SwapState::NotApplied, Some(final_state)))?;

    let installed = c_name(request.installed)
        .map_err(|_| failure(SwapFailureKind::InvalidRequest, SwapState::NotApplied, None))?;
    let staged = c_name(request.staged)
        .map_err(|_| failure(SwapFailureKind::InvalidRequest, SwapState::NotApplied, None))?;
    let exchanged = unsafe {
        libc::renameatx_np(
            parsed.as_raw_fd(),
            installed.as_ptr(),
            parsed.as_raw_fd(),
            staged.as_ptr(),
            libc::RENAME_SWAP as c_uint,
        )
    };
    let syscall = if exchanged == 0 {
        Ok(())
    } else {
        Err(io::Error::last_os_error())
    };

    // Irrespective of the return value, establish the actual names from disk.
    let after = observe(&parsed, request.installed, request.staged);
    let swapped_ok = after.installed == ObservedEntry::Directory(request.expected_staged)
        && after.staged == ObservedEntry::Directory(request.expected_installed);
    let unchanged_ok = after.installed == ObservedEntry::Directory(request.expected_installed)
        && after.staged == ObservedEntry::Directory(request.expected_staged);
    if let Err(error) = syscall {
        return Err(failure(
            map_rename_error(&error),
            if swapped_ok {
                SwapState::Applied
            } else if unchanged_ok {
                SwapState::NotApplied
            } else {
                SwapState::Uncertain
            },
            Some(after),
        ));
    }
    if !swapped_ok {
        return Err(failure(
            SwapFailureKind::VerificationFailed,
            SwapState::Uncertain,
            Some(after),
        ));
    }
    let sync = sync_parent(&parsed);
    // The exchange is only locatable through the caller's absolute path. If
    // that path no longer binds the parent after the swap, the outcome cannot
    // be reported as applied even though the bound descriptor saw the exchange.
    if let Err(kind) = path_still_matches(request.parent, &parsed, parent_identity) {
        return Err(failure(kind, SwapState::Uncertain, Some(after)));
    }
    // The receipt must describe the names that exist after the parent sync,
    // not only the path binding observed before it.
    let settled = observe(&parsed, request.installed, request.staged);
    if settled.parent != Some(parent_identity)
        || settled.installed != ObservedEntry::Directory(request.expected_staged)
        || settled.staged != ObservedEntry::Directory(request.expected_installed)
    {
        return Err(failure(
            SwapFailureKind::VerificationFailed,
            SwapState::Uncertain,
            Some(settled),
        ));
    }
    if sync.is_err() {
        return Err(failure(
            SwapFailureKind::SyncFailed,
            SwapState::Applied,
            Some(settled),
        ));
    }

    Ok(SwapReceipt {
        parent: parent_identity,
        installed: request.installed.to_owned(),
        staged: request.staged.to_owned(),
        installed_before: request.expected_installed,
        staged_before: request.expected_staged,
        installed_after: request.expected_staged,
        staged_after: request.expected_installed,
    })
}

/// A request to install a verified `Sluice.app` candidate into one of the
/// two canonical `/Applications` parents from an independent private staging directory
/// on the same volume.
///
/// Every identity in the request must come from a caller observation of the
/// exact opened directory: [`observe_install_pins`] observes all four through
/// the same trust policy this exchange applies, and the primitive re-derives
/// them from the descriptors it binds and refuses to act when any does not
/// match. The caller is responsible for verifying the candidate bundle between
/// that observation and this call.
pub(crate) struct InstallRequest<'a> {
    /// `/Applications` or `home/Applications`, already canonical. The home
    /// directory is never taken from this request: the primitive derives it
    /// from the OS account record.
    pub(crate) applications: &'a Path,
    /// Must be exactly `Sluice.app`: this updater installs one named App.
    pub(crate) installed: &'a OsStr,
    /// Independent absolute staging directory holding the verified candidate.
    pub(crate) staging: &'a Path,
    /// Candidate bundle name inside `staging` (single component).
    pub(crate) staged: &'a OsStr,
    /// The location the caller's policy decided on for `applications`.
    pub(crate) expected_location: InstallLocation,
    pub(crate) expected_applications: DirectoryIdentity,
    pub(crate) expected_installed: DirectoryIdentity,
    pub(crate) expected_staging: DirectoryIdentity,
    pub(crate) expected_staged: DirectoryIdentity,
}

/// Verified result of a completed install exchange.
#[derive(Clone, Debug, PartialEq, Eq)]
pub(crate) struct InstallReceipt {
    pub(crate) location: InstallLocation,
    pub(crate) applications: DirectoryIdentity,
    pub(crate) staging: DirectoryIdentity,
    pub(crate) installed: OsString,
    /// After the exchange this name, inside the staging directory, holds the
    /// old App. The caller must keep it as the backup; nothing here deletes it.
    pub(crate) staged: OsString,
    pub(crate) installed_before: DirectoryIdentity,
    pub(crate) staged_before: DirectoryIdentity,
    /// After the exchange the installed name holds the verified candidate.
    pub(crate) installed_after: DirectoryIdentity,
    /// After the exchange the staged name holds the old App.
    pub(crate) staged_after: DirectoryIdentity,
}

/// The identities a caller must pin in an [`InstallRequest`], observed through
/// the same bound descriptors and trust policy the exchange will use.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub(crate) struct InstallPins {
    pub(crate) location: InstallLocation,
    pub(crate) applications: DirectoryIdentity,
    pub(crate) installed: DirectoryIdentity,
    pub(crate) staging: DirectoryIdentity,
    pub(crate) staged: DirectoryIdentity,
}

/// Observe the installed parent, the private staging parent and both bundle
/// names without following any symlink component. The caller verifies the
/// candidate bundle separately and then passes these identities to
/// [`install_app`], which re-observes them from freshly bound descriptors.
pub(crate) fn observe_install_pins(
    applications: &Path,
    installed: &OsStr,
    staging: &Path,
    staged: &OsStr,
) -> Result<InstallPins, io::Error> {
    let home = current_home().ok_or_else(|| io::Error::from(io::ErrorKind::NotFound))?;
    observe_install_pins_in(applications, installed, staging, staged, &home)
}

/// Fixture form of [`observe_install_pins`] that takes the home directory
/// explicitly so tests can observe a two-parent temporary fixture.
#[cfg(test)]
pub(crate) fn observe_install_pins_with_home(
    applications: &Path,
    installed: &OsStr,
    staging: &Path,
    staged: &OsStr,
    home: &Path,
) -> Result<InstallPins, io::Error> {
    observe_install_pins_in(applications, installed, staging, staged, home)
}

fn observe_install_pins_in(
    applications: &Path,
    installed: &OsStr,
    staging: &Path,
    staged: &OsStr,
    home: &Path,
) -> Result<InstallPins, io::Error> {
    let location = install_location(applications, home)
        .ok_or_else(|| io::Error::from(io::ErrorKind::InvalidInput))?;
    validate_name(installed)?;
    validate_name(staged)?;
    let applications_fd = open_parent_with(applications, FinalTrust::Install { home })?;
    let staging_fd = open_parent_with(staging, FinalTrust::PrivateStaging)?;
    let applications_identity = metadata_identity(&applications_fd)
        .ok_or_else(|| io::Error::from(io::ErrorKind::NotADirectory))?;
    let staging_identity = metadata_identity(&staging_fd)
        .ok_or_else(|| io::Error::from(io::ErrorKind::NotADirectory))?;
    Ok(InstallPins {
        location,
        applications: applications_identity,
        installed: observe_identity(&applications_fd, installed, EntryTrust::Installed(location))?,
        staging: staging_identity,
        staged: observe_identity(&staging_fd, staged, EntryTrust::CurrentUser)?,
    })
}

fn observe_identity(
    parent: &File,
    name: &OsStr,
    trust: EntryTrust,
) -> Result<DirectoryIdentity, io::Error> {
    match observe_entry_with(parent, name, trust) {
        ObservedEntry::Directory(identity) => Ok(identity),
        ObservedEntry::Missing => Err(io::Error::from(io::ErrorKind::NotFound)),
        ObservedEntry::NotDirectory => Err(io::Error::from(io::ErrorKind::NotADirectory)),
        ObservedEntry::Unreadable => Err(io::Error::other("install entry is unreadable")),
        ObservedEntry::UnsafeDirectory(_) => Err(io::Error::from(io::ErrorKind::PermissionDenied)),
    }
}

/// Atomically exchange the installed App with the verified candidate across two
/// Fixture entry for the raw exchange: production installs must go through
/// [`install_prepared_update`], which derives every identity from a
/// [`PreparedUpdate`] and the authenticated installed App instead of accepting
/// a caller-built request.
#[cfg(test)]
pub(crate) fn install_app(request: &InstallRequest<'_>) -> Result<InstallReceipt, SwapFailure> {
    let Some(home) = current_home() else {
        return Err(SwapFailure {
            kind: SwapFailureKind::LocationUnsupported,
            state: SwapState::NotApplied,
            observed: None,
        });
    };
    install_directories(request, &home, sync_install_parents)
}

/// Sync both directories that the one exchange changed. Both are attempted even
/// when the first fails, so the caller can report the most durable state.
fn sync_install_parents(applications: &File, staging: &File) -> io::Result<()> {
    let applications = fsync_directory(applications);
    let staging = fsync_directory(staging);
    applications.and(staging)
}

/// Same install exchange with the parent sync injected and the account home
/// supplied by a fixture, so a test can make a post-swap sync failure
/// deterministic, perturb either absolute path at exactly the moment between
/// the real exchange and the re-check, and use a temporary home instead of the
/// real one. Production callers always take the home from the account record.
#[cfg(test)]
pub(crate) fn install_with_sync(
    request: &InstallRequest<'_>,
    home: &Path,
    sync_parents: impl FnOnce(&File, &File) -> io::Result<()>,
) -> Result<InstallReceipt, SwapFailure> {
    install_directories(request, home, sync_parents)
}

fn install_directories(
    request: &InstallRequest<'_>,
    home: &Path,
    sync_parents: impl FnOnce(&File, &File) -> io::Result<()>,
) -> Result<InstallReceipt, SwapFailure> {
    let failure =
        |kind: SwapFailureKind, state: SwapState, observed: Option<Observation>| SwapFailure {
            kind,
            state,
            observed: observed.map(Box::new),
        };
    if !valid_parent(home)
        || !valid_parent(request.applications)
        || !valid_parent(request.staging)
        || request.applications == request.staging
        || request.installed != OsStr::new(APP_BUNDLE_NAME)
        || validate_name(request.staged).is_err()
    {
        return Err(failure(
            SwapFailureKind::InvalidRequest,
            SwapState::NotApplied,
            None,
        ));
    }
    // The path spelling alone decides which supported location this is; a
    // caller cannot claim one kind for the other. Ownership facts are checked
    // against the bound descriptor right after it opens.
    let Some(location) = install_location(request.applications, home) else {
        return Err(failure(
            SwapFailureKind::LocationUnsupported,
            SwapState::NotApplied,
            None,
        ));
    };
    if location != request.expected_location {
        return Err(failure(
            SwapFailureKind::InvalidRequest,
            SwapState::NotApplied,
            None,
        ));
    }

    // Bind the installed parent through the location policy: only the exact
    // system directory and the current user's own canonical one are accepted.
    let applications_trust = FinalTrust::Install { home };
    let applications_fd = open_parent_with(request.applications, applications_trust)
        .map_err(|error| failure(parent_failure_kind(&error), SwapState::NotApplied, None))?;
    let applications = metadata_identity(&applications_fd).ok_or_else(|| {
        failure(
            SwapFailureKind::ParentUnavailable,
            SwapState::NotApplied,
            None,
        )
    })?;
    if applications != request.expected_applications {
        return Err(failure(
            SwapFailureKind::ParentChanged,
            SwapState::NotApplied,
            None,
        ));
    }
    // The staging parent is a separate, private directory this user owns. It is
    // bound independently, so the exchange never depends on one descriptor
    // standing in for both names.
    let staging_fd = open_parent_with(request.staging, FinalTrust::PrivateStaging)
        .map_err(|error| failure(staging_failure_kind(&error), SwapState::NotApplied, None))?;
    let staging = metadata_identity(&staging_fd).ok_or_else(|| {
        failure(
            SwapFailureKind::StagingUnavailable,
            SwapState::NotApplied,
            None,
        )
    })?;
    if staging != request.expected_staging {
        return Err(failure(
            SwapFailureKind::StagingChanged,
            SwapState::NotApplied,
            None,
        ));
    }
    // Two different paths can still bind the same directory; exchanging a
    // directory with itself is never a valid install.
    if applications.names_same_node(&staging) {
        return Err(failure(
            SwapFailureKind::InvalidRequest,
            SwapState::NotApplied,
            None,
        ));
    }

    // One exchange can only move entries within one volume.
    if applications.dev != staging.dev {
        return Err(failure(
            SwapFailureKind::NotSameVolume,
            SwapState::NotApplied,
            None,
        ));
    }

    let before = observe_install(
        &applications_fd,
        &staging_fd,
        request,
        EntryTrust::Installed(location),
        EntryTrust::CurrentUser,
    );
    check_install(
        &before,
        request,
        applications,
        staging,
        SwapFailureKind::EntryUnavailable,
    )?;

    // Re-check both absolute paths and both bound identities immediately before
    // the only mutating call.
    path_still_matches_with(
        request.applications,
        &applications_fd,
        applications,
        applications_trust,
    )
    .map_err(|kind| failure(kind, SwapState::NotApplied, Some(before)))?;
    path_still_matches_with(
        request.staging,
        &staging_fd,
        staging,
        FinalTrust::PrivateStaging,
    )
    .map_err(|kind| {
        failure(
            staging_failure_kind_from_swap(kind),
            SwapState::NotApplied,
            Some(before),
        )
    })?;

    let final_state = observe_install(
        &applications_fd,
        &staging_fd,
        request,
        EntryTrust::Installed(location),
        EntryTrust::CurrentUser,
    );
    check_install(
        &final_state,
        request,
        applications,
        staging,
        SwapFailureKind::EntryUnavailable,
    )?;

    let installed = c_name(request.installed)
        .map_err(|_| failure(SwapFailureKind::InvalidRequest, SwapState::NotApplied, None))?;
    let staged = c_name(request.staged)
        .map_err(|_| failure(SwapFailureKind::InvalidRequest, SwapState::NotApplied, None))?;
    let exchanged = unsafe {
        libc::renameatx_np(
            applications_fd.as_raw_fd(),
            installed.as_ptr(),
            staging_fd.as_raw_fd(),
            staged.as_ptr(),
            libc::RENAME_SWAP as c_uint,
        )
    };
    let syscall = if exchanged == 0 {
        Ok(())
    } else {
        Err(io::Error::last_os_error())
    };

    // Establish the actual names from disk irrespective of the return value.
    // After the exchange the installed name holds the candidate and the
    // staged name holds the previously installed App, so both are read under
    // the installed-bundle policy of this location.
    let after = observe_install(
        &applications_fd,
        &staging_fd,
        request,
        EntryTrust::Installed(location),
        EntryTrust::Installed(location),
    );
    let applied_ok = after.installed == ObservedEntry::Directory(request.expected_staged)
        && after.staged == ObservedEntry::Directory(request.expected_installed);
    let unchanged_ok = after.installed == ObservedEntry::Directory(request.expected_installed)
        && after.staged == ObservedEntry::Directory(request.expected_staged);
    if let Err(error) = syscall {
        return Err(failure(
            map_rename_error(&error),
            if applied_ok {
                SwapState::Applied
            } else if unchanged_ok {
                SwapState::NotApplied
            } else {
                SwapState::Uncertain
            },
            Some(after),
        ));
    }
    if !applied_ok {
        return Err(failure(
            SwapFailureKind::VerificationFailed,
            SwapState::Uncertain,
            Some(after),
        ));
    }
    let synced = sync_parents(&applications_fd, &staging_fd);
    // The exchange is only locatable through the caller's absolute paths. If
    // either path no longer binds its parent after the swap, the outcome cannot
    // be reported as applied even though the bound descriptors saw the
    // exchange.
    path_still_matches_with(
        request.applications,
        &applications_fd,
        applications,
        applications_trust,
    )
    .map_err(|kind| failure(kind, SwapState::Uncertain, Some(after)))?;
    path_still_matches_with(
        request.staging,
        &staging_fd,
        staging,
        FinalTrust::PrivateStaging,
    )
    .map_err(|kind| {
        failure(
            staging_failure_kind_from_swap(kind),
            SwapState::Uncertain,
            Some(after),
        )
    })?;
    // Both parent directories have now been synced. Re-observe the two names
    // through the still-bound descriptors: a receipt may only describe the
    // identities that exist after the sync, not the request's expectation.
    let settled = observe_install(
        &applications_fd,
        &staging_fd,
        request,
        EntryTrust::Installed(location),
        EntryTrust::Installed(location),
    );
    if settled.parent != Some(applications)
        || settled.staging_parent != Some(staging)
        || settled.installed != ObservedEntry::Directory(request.expected_staged)
        || settled.staged != ObservedEntry::Directory(request.expected_installed)
    {
        return Err(failure(
            SwapFailureKind::VerificationFailed,
            SwapState::Uncertain,
            Some(settled),
        ));
    }
    if synced.is_err() {
        return Err(failure(
            SwapFailureKind::SyncFailed,
            SwapState::Applied,
            Some(settled),
        ));
    }

    Ok(InstallReceipt {
        location,
        applications,
        staging,
        installed: request.installed.to_owned(),
        staged: request.staged.to_owned(),
        installed_before: request.expected_installed,
        staged_before: request.expected_staged,
        installed_after: request.expected_staged,
        staged_after: request.expected_installed,
    })
}

// ---------------------------------------------------------------------------
// The reviewed native install entry.
// ---------------------------------------------------------------------------

/// The typed result of one prepared install.
#[derive(Debug)]
pub(crate) struct InstalledUpdate {
    receipt: InstallReceipt,
    old_app: InstalledApp,
    new_app: VerifiedApp,
    target: ReleaseTarget,
    staging: PathBuf,
}

impl InstalledUpdate {
    pub(crate) fn receipt(&self) -> &InstallReceipt {
        &self.receipt
    }

    /// The verified signed identity of the App that was moved aside. Its
    /// recorded path is the pre-exchange location; after an applied exchange
    /// the same App is at [`Self::backup_path`].
    pub(crate) fn old_app(&self) -> &InstalledApp {
        &self.old_app
    }

    /// The verified signed identity that now occupies the installed name. Its
    /// recorded path is the pre-exchange staging location; the same App is at
    /// the installed path after an applied exchange.
    pub(crate) fn new_app(&self) -> &VerifiedApp {
        &self.new_app
    }

    pub(crate) fn target(&self) -> &ReleaseTarget {
        &self.target
    }

    /// The kept private staging directory. A successful exchange leaves the old
    /// App under [`Self::receipt`]'s staged name; this module never removes it.
    pub(crate) fn staging_path(&self) -> &Path {
        &self.staging
    }

    /// The moved-aside old App after an applied exchange: the only backup.
    pub(crate) fn backup_path(&self) -> PathBuf {
        self.staging.join(&self.receipt.staged)
    }
}

/// Why [`install_prepared_update`] stopped.
#[derive(Debug)]
pub(crate) enum InstallError {
    /// The account home is unavailable or not a safe absolute directory.
    LocationUnsupported,
    /// The installed or staging directory could not be observed under the
    /// location and private-staging policy.
    Pins(io::Error),
    /// The currently installed App did not authenticate as the pinned old App.
    Installed(BundleError),
    /// The staged tree no longer matches the prepared signed facts.
    Staged(BundleError),
    /// The tree or directory pin changed between verification and observation.
    Changed,
    /// The selected release is not a strict version upgrade of the installed
    /// App.
    NotAnUpgrade,
    /// The exchange step returned this outcome. `failure` reports the state and
    /// disk observation; the kept `staging` directory may hold the old App as
    /// the backup.
    Exchange {
        failure: SwapFailure,
        staging: PathBuf,
    },
}

impl InstallError {
    /// The shared error code for the future status/UI mapping.
    pub(crate) fn code(&self) -> Code {
        match self {
            Self::LocationUnsupported => Code::Unsupported,
            Self::Pins(_) => Code::Io,
            Self::Installed(error) | Self::Staged(error) => error.code(),
            Self::Changed => Code::SourceChanged,
            Self::NotAnUpgrade => Code::SourceInvalid,
            Self::Exchange { failure, .. } => match failure.kind {
                SwapFailureKind::LocationUnsupported
                | SwapFailureKind::Unsupported
                | SwapFailureKind::ParentUnsafe
                | SwapFailureKind::StagingUnsafe
                | SwapFailureKind::EntryUnsafe
                | SwapFailureKind::RenameDenied => Code::Unsupported,
                SwapFailureKind::ParentChanged
                | SwapFailureKind::StagingChanged
                | SwapFailureKind::EntryChanged => Code::SourceChanged,
                _ => Code::Io,
            },
        }
    }

    /// The primitive's state only when the exchange actually ran.
    pub(crate) fn state(&self) -> Option<SwapState> {
        match self {
            Self::Exchange { failure, .. } => Some(failure.state),
            _ => None,
        }
    }

    /// The kept staging tree that may hold the old App as the backup.
    pub(crate) fn staging_path(&self) -> Option<&Path> {
        match self {
            Self::Exchange { staging, .. } => Some(staging),
            _ => None,
        }
    }

    /// Whether a retained staging tree may be removed.
    ///
    /// Only disk facts that prove the exchange never happened permit cleanup of
    /// a tree this entry handed back. Any applied or uncertain outcome keeps it:
    /// it holds the only backup of the old App, and a caller must never delete
    /// it eagerly. Failures before the exchange retain nothing at all.
    pub(crate) fn may_discard_staging(&self) -> bool {
        matches!(self.state(), Some(SwapState::NotApplied))
    }
}

impl std::error::Error for InstallError {}

impl fmt::Display for InstallError {
    fn fmt(&self, formatter: &mut fmt::Formatter<'_>) -> fmt::Result {
        match self {
            Self::LocationUnsupported => write!(formatter, "install location is not supported"),
            Self::Pins(error) => write!(formatter, "install pins are unavailable: {error}"),
            Self::Installed(error) | Self::Staged(error) => error.fmt(formatter),
            Self::Changed => write!(formatter, "install tree changed after verification"),
            Self::NotAnUpgrade => write!(formatter, "release is not a strict upgrade"),
            Self::Exchange { failure, .. } => failure.fmt(formatter),
        }
    }
}

/// Install one prepared candidate over the App that is currently running.
///
/// This is the only production composition of preparation with the exchange.
/// The candidate is the opaque [`PreparedUpdate`]; the installed App is
/// authenticated here against the pinned old identity. The measured sealed
/// build, signed Core digest and whole archive-derived App digest are matched
/// against the extraction's directory pins before the one mutating syscall.
///
/// The install location is derived from the executing bundle: this entry
/// replaces the App it is running from and nothing else. A translocated DMG
/// run, a bare helper, a `sudo` process or a different installed copy is
/// refused before any directory is opened.
///
/// This is not an IPC or GUI entry. A later native slice must own restart,
/// intent and Core scheduling around it.
pub(crate) fn install_prepared_update(
    prepared: PreparedUpdate,
    expected_old: &ExpectedInstalled<'_>,
) -> Result<InstalledUpdate, InstallError> {
    let Some(home) = current_home() else {
        return Err(InstallError::LocationUnsupported);
    };
    let executable = std::env::current_exe()
        .ok()
        .and_then(|executable| fs::canonicalize(executable).ok())
        .ok_or(InstallError::LocationUnsupported)?;
    let running = bundle_of_executable(&executable).ok_or(InstallError::LocationUnsupported)?;
    let location =
        running_install_location(running, &home).ok_or(InstallError::LocationUnsupported)?;
    install_prepared_in(
        prepared,
        location,
        expected_old,
        &home,
        &SystemRunner,
        sync_install_parents,
    )
}

/// The install location that owns the App bundle the process runs from.
///
/// Only the two exact supported bundle paths are accepted: whatever the running
/// executable is, it cannot redirect the replacement to another App.
pub(crate) fn running_install_location(bundle: &Path, home: &Path) -> Option<InstallLocation> {
    if bundle == Path::new(SYSTEM_APPLICATIONS).join(APP_BUNDLE_NAME) {
        return Some(InstallLocation::System);
    }
    if valid_parent(home) && bundle == home.join(USER_APPLICATIONS).join(APP_BUNDLE_NAME) {
        return Some(InstallLocation::User);
    }
    None
}

/// `<...>/Sluice.app/Contents/MacOS/sluice-gui` names the bundle
/// that contains it. Anything else — a bare binary, a test harness, a path with
/// unexpected components, a translocated DMG mount — names no installable App.
pub(crate) fn bundle_of_executable(executable: &Path) -> Option<&Path> {
    if !executable.is_absolute()
        || executable.file_name() != Some(OsStr::new(bundle::GUI_EXECUTABLE))
    {
        return None;
    }
    let macos = executable.parent()?;
    let contents = macos.parent()?;
    let app = contents.parent()?;
    if macos.file_name() != Some(OsStr::new("MacOS"))
        || contents.file_name() != Some(OsStr::new("Contents"))
        || app.file_name() != Some(OsStr::new(APP_BUNDLE_NAME))
    {
        return None;
    }
    Some(app)
}

/// Fixture seam: the same typed entry with an injected account home, verifier
/// and parent sync, so the test can run entirely below a temporary root and
/// make a post-exchange sync failure deterministic.
#[cfg(test)]
pub(crate) fn install_prepared_update_with(
    prepared: PreparedUpdate,
    location: InstallLocation,
    expected_old: &ExpectedInstalled<'_>,
    home: &Path,
    runner: &dyn Runner,
    sync_parents: impl FnOnce(&File, &File) -> io::Result<()>,
) -> Result<InstalledUpdate, InstallError> {
    install_prepared_in(prepared, location, expected_old, home, runner, sync_parents)
}

fn install_prepared_in(
    prepared: PreparedUpdate,
    location: InstallLocation,
    expected_old: &ExpectedInstalled<'_>,
    home: &Path,
    runner: &dyn Runner,
    sync_parents: impl FnOnce(&File, &File) -> io::Result<()>,
) -> Result<InstalledUpdate, InstallError> {
    if !valid_parent(home) {
        return Err(InstallError::LocationUnsupported);
    }
    let applications = match location {
        InstallLocation::System => PathBuf::from(SYSTEM_APPLICATIONS),
        InstallLocation::User => home.join(USER_APPLICATIONS),
    };
    let staging = prepared.staged().staging_path().to_path_buf();
    let staged_bundle = prepared.staged().bundle_path().to_path_buf();
    if staged_bundle.as_path() != staging.join(bundle::BUNDLE_NAME).as_path() {
        return Err(InstallError::Changed);
    }

    // Bind the exact installed and staged directory entries before reading
    // either App. The observation applies the install-location policy and the
    // private-staging policy.
    let pins = observe_install_pins_in(
        &applications,
        OsStr::new(APP_BUNDLE_NAME),
        &staging,
        OsStr::new(bundle::BUNDLE_NAME),
        home,
    )
    .map_err(InstallError::Pins)?;
    if !pins.staging.matches_node(prepared.staging_node())
        || !pins.staged.matches_node(prepared.verified_app().app_node())
    {
        return Err(InstallError::Changed);
    }
    // Separately authenticate the App currently installed at the pinned path.
    // The verifier enforces the Developer ID requirement, the pinned team and
    // bundle identifier, and measures the signed old App identity.
    let installed = bundle::verify_installed_app_with_runner(
        &applications.join(APP_BUNDLE_NAME),
        expected_old,
        runner,
    )
    .map_err(InstallError::Installed)?;
    // The authenticated bytes must belong to the exact installed directory the
    // exchange would move aside.
    if !pins.installed.matches_node(installed.app_node()) {
        return Err(InstallError::Changed);
    }
    // The directory the exchange would move must still be the one whose bytes
    // were just authenticated.
    let after_installed = observe_install_pins_in(
        &applications,
        OsStr::new(APP_BUNDLE_NAME),
        &staging,
        OsStr::new(bundle::BUNDLE_NAME),
        home,
    )
    .map_err(InstallError::Pins)?;
    if after_installed != pins {
        return Err(InstallError::Changed);
    }
    let old_patch = installed
        .bound()
        .release_patch()
        .ok_or(InstallError::NotAnUpgrade)?;
    if prepared.target().version() <= Version::stable(old_patch) {
        return Err(InstallError::NotAnUpgrade);
    }

    // Bind the prepared sealed build, normalized Core digest and the measured
    // signed Core digest to the exact staged tree before mutation. A mismatch
    // means the staged tree is no longer the one the signed archive produced.
    let reverified = {
        let facts = prepared.verified_app().bound();
        let expected = ExpectedBundle::new(facts.version(), facts.commit(), facts.team_id())
            .and_then(|expected| expected.with_bundle_build(facts.bundle_build()))
            .and_then(|expected| expected.with_core_code_sha256(facts.core().code_sha256()))
            .and_then(|expected| expected.with_core_binary_sha256(facts.core().binary_sha256()))
            .map_err(InstallError::Staged)?;
        bundle::verify_staged_app_with_runner(&staged_bundle, &expected, runner)
            .map_err(InstallError::Staged)?
    };
    if reverified.bound().bundle_build() != prepared.bundle_build()
        || reverified.bound().core().binary_sha256() != prepared.core_binary_sha256()
        || reverified.bound().core().build_id() != prepared.core_build_id()
    {
        return Err(InstallError::Changed);
    }
    // The measured staged tree must be the directory named by the pin; a
    // replacement between the pin observation and verification would otherwise
    // exchange a tree that was never authenticated.
    if !pins.staged.matches_node(reverified.app_node()) {
        return Err(InstallError::Changed);
    }
    prepared
        .staged()
        .verify_tree()
        .map_err(|_| InstallError::Changed)?;
    // Re-observe after measuring: the pins must describe the trees that were
    // just verified, and the exchange will re-check them immediately before the
    // syscall.
    let settled = observe_install_pins_in(
        &applications,
        OsStr::new(APP_BUNDLE_NAME),
        &staging,
        OsStr::new(bundle::BUNDLE_NAME),
        home,
    )
    .map_err(InstallError::Pins)?;
    if settled != pins {
        return Err(InstallError::Changed);
    }

    // Transfer the extraction owner before the syscall. From here on the
    // staging tree may hold the moved-aside old App and is never removed by
    // this module; dropping a `StagedApp` after the exchange would delete the
    // only backup.
    let (mut staged, _prepared_app, target) = prepared.into_parts();
    staged.disarm_cleanup();

    let request = InstallRequest {
        applications: &applications,
        installed: OsStr::new(APP_BUNDLE_NAME),
        staging: &staging,
        staged: OsStr::new(bundle::BUNDLE_NAME),
        expected_location: location,
        expected_applications: pins.applications,
        expected_installed: pins.installed,
        expected_staging: pins.staging,
        expected_staged: pins.staged,
    };
    match install_directories(&request, home, sync_parents) {
        Ok(receipt) => Ok(InstalledUpdate {
            receipt,
            old_app: installed,
            new_app: reverified,
            target,
            staging,
        }),
        Err(failure) => Err(InstallError::Exchange { failure, staging }),
    }
}

/// Observe both parents and both names under the ownership policy that applies
/// to each name at this point in the operation. Before the swap the installed
/// name holds the previously installed App and the staged name holds the
/// verified candidate; after a successful swap those roles are reversed, and
/// the candidate must satisfy the narrower current-user policy either way.
fn observe_install(
    applications: &File,
    staging: &File,
    request: &InstallRequest<'_>,
    installed_trust: EntryTrust,
    staged_trust: EntryTrust,
) -> Observation {
    Observation {
        parent: metadata_identity(applications),
        staging_parent: metadata_identity(staging),
        installed: observe_entry_with(applications, request.installed, installed_trust),
        staged: observe_entry_with(staging, request.staged, staged_trust),
    }
}

fn check_install(
    observed: &Observation,
    request: &InstallRequest<'_>,
    applications: DirectoryIdentity,
    staging: DirectoryIdentity,
    missing_kind: SwapFailureKind,
) -> Result<(), SwapFailure> {
    let failure = |kind: SwapFailureKind, observed: &Observation| SwapFailure {
        kind,
        state: SwapState::NotApplied,
        observed: Some(Box::new(*observed)),
    };
    if observed.parent != Some(applications) {
        return Err(failure(SwapFailureKind::ParentChanged, observed));
    }
    if observed.staging_parent != Some(staging) {
        return Err(failure(SwapFailureKind::StagingChanged, observed));
    }
    check_entry(observed.installed, request.expected_installed, missing_kind)
        .map_err(|kind| failure(kind, observed))?;
    check_entry(observed.staged, request.expected_staged, missing_kind)
        .map_err(|kind| failure(kind, observed))?;
    Ok(())
}

fn names_one_directory(installed: ObservedEntry, staged: ObservedEntry) -> bool {
    match (installed, staged) {
        (ObservedEntry::Directory(left), ObservedEntry::Directory(right)) => {
            left.names_same_node(&right)
        }
        _ => false,
    }
}

fn check_entry(
    observed: ObservedEntry,
    expected: DirectoryIdentity,
    missing_kind: SwapFailureKind,
) -> Result<(), SwapFailureKind> {
    match observed {
        ObservedEntry::Directory(identity) if identity == expected => Ok(()),
        ObservedEntry::Directory(_) => Err(SwapFailureKind::EntryChanged),
        ObservedEntry::UnsafeDirectory(_) => Err(SwapFailureKind::EntryUnsafe),
        ObservedEntry::NotDirectory => Err(SwapFailureKind::NotDirectory),
        ObservedEntry::Missing => Err(missing_kind),
        ObservedEntry::Unreadable => Err(SwapFailureKind::EntryUnreadable),
    }
}

fn observe(parent: &File, installed: &OsStr, staged: &OsStr) -> Observation {
    Observation {
        parent: metadata_identity(parent),
        staging_parent: None,
        installed: observe_entry(parent, installed),
        staged: observe_entry(parent, staged),
    }
}

fn observe_entry(parent: &File, name: &OsStr) -> ObservedEntry {
    observe_entry_with(parent, name, EntryTrust::CurrentUser)
}

fn observe_entry_with(parent: &File, name: &OsStr, trust: EntryTrust) -> ObservedEntry {
    let stat = match stat_at(parent, name) {
        Ok(stat) => stat,
        Err(error) if error.kind() == io::ErrorKind::NotFound => return ObservedEntry::Missing,
        Err(_) => return ObservedEntry::Unreadable,
    };
    if stat.st_mode & libc::S_IFMT != libc::S_IFDIR {
        return ObservedEntry::NotDirectory;
    }
    let stat_identity = DirectoryIdentity::from_stat(&stat);
    if !trust.accepts(&stat_identity) {
        return ObservedEntry::UnsafeDirectory(stat_identity);
    }
    // The mode alone does not bind the ACL: inspect it through the descriptor
    // that would be exchanged, and fail closed when it cannot be established.
    // The opened descriptor's identity is authoritative, so a replacement
    // between stat and open surfaces as a different directory rather than as
    // the identity that was just observed by name.
    let Ok(opened) = open_at_directory(parent, name) else {
        return ObservedEntry::UnsafeDirectory(stat_identity);
    };
    let Some(identity) = metadata_identity(&opened) else {
        return ObservedEntry::UnsafeDirectory(stat_identity);
    };
    if !trust.accepts(&identity) || !acl_is_safe(&opened) {
        return ObservedEntry::UnsafeDirectory(identity);
    }
    ObservedEntry::Directory(identity)
}

fn metadata_identity(file: &File) -> Option<DirectoryIdentity> {
    let metadata = file.metadata().ok()?;
    if !metadata.is_dir() {
        return None;
    }
    Some(DirectoryIdentity::from_metadata(&metadata))
}

/// Re-open the absolute parent path through the same no-symlink walk and
/// require it to still resolve to the bound descriptor.
fn path_still_matches(
    path: &Path,
    bound: &File,
    expected: DirectoryIdentity,
) -> Result<(), SwapFailureKind> {
    path_still_matches_with(path, bound, expected, FinalTrust::OwnerOnly)
}

fn path_still_matches_with(
    path: &Path,
    bound: &File,
    expected: DirectoryIdentity,
    trust: FinalTrust<'_>,
) -> Result<(), SwapFailureKind> {
    let reopened = open_parent_with(path, trust).map_err(|error| parent_failure_kind(&error))?;
    let reopened = metadata_identity(&reopened).ok_or(SwapFailureKind::ParentChanged)?;
    if reopened != expected {
        return Err(SwapFailureKind::ParentChanged);
    }
    let bound = metadata_identity(bound).ok_or(SwapFailureKind::ParentChanged)?;
    if bound != expected {
        return Err(SwapFailureKind::ParentChanged);
    }
    Ok(())
}

fn open_parent(path: &Path) -> io::Result<File> {
    open_parent_with(path, FinalTrust::OwnerOnly)
}

/// Open the absolute parent path component by component with `O_NOFOLLOW`,
/// require every component to stay the same directory it was just observed as,
/// and require the final directory to satisfy `trust` with an inspectable
/// extended ACL. Earlier components must be root-owned or owned by this user
/// and not group/other writable: a writable ancestor can replace the next name
/// in the chain.
fn open_parent_with(path: &Path, trust: FinalTrust<'_>) -> io::Result<File> {
    if !valid_parent(path) {
        return Err(io::Error::from(io::ErrorKind::InvalidInput));
    }
    let root = File::open("/")?;
    // `/` is the first component of every parent path: if it were writable by
    // anyone else, no later component could be trusted.
    let root_identity =
        metadata_identity(&root).ok_or_else(|| io::Error::from(io::ErrorKind::PermissionDenied))?;
    if !root_identity.is_trusted_intermediate() || !acl_is_safe(&root) {
        return Err(io::Error::from(io::ErrorKind::PermissionDenied));
    }
    let mut directory = root;
    let parts = path.components().skip(1).collect::<Vec<_>>();
    let last = parts
        .len()
        .checked_sub(1)
        .ok_or_else(|| io::Error::from(io::ErrorKind::InvalidInput))?;
    for (index, part) in parts.iter().enumerate() {
        let Component::Normal(name) = part else {
            return Err(io::Error::from(io::ErrorKind::InvalidInput));
        };
        let absolute = component_path(path, index);
        let before = fs::symlink_metadata(&absolute)?;
        if before.file_type().is_symlink() {
            return Err(io::Error::from(io::ErrorKind::InvalidInput));
        }
        let opened = open_at_directory(&directory, name)?;
        let metadata = opened.metadata()?;
        if !metadata.is_dir() || before.dev() != metadata.dev() || before.ino() != metadata.ino() {
            return Err(io::Error::from(io::ErrorKind::InvalidInput));
        }
        let identity = DirectoryIdentity::from_metadata(&metadata);
        let trusted = if index == last {
            trust.accepts(path, &identity)
        } else {
            // A writable ancestor could replace this component between the
            // identity check and the exchange.
            identity.is_trusted_intermediate()
        };
        // The mode bits of either kind of component must not be widened by an
        // ACL that grants another principal write authority.
        if !trusted || !acl_is_safe(&opened) {
            return Err(io::Error::from(io::ErrorKind::PermissionDenied));
        }
        directory = opened;
    }
    Ok(directory)
}

fn component_path(path: &Path, index: usize) -> PathBuf {
    let mut prefix = PathBuf::from("/");
    for part in path.components().skip(1).take(index + 1) {
        prefix.push(part.as_os_str());
    }
    prefix
}

fn valid_parent(path: &Path) -> bool {
    let bytes = path.as_os_str().as_bytes();
    path.is_absolute()
        && !path
            .components()
            .any(|c| matches!(c, Component::CurDir | Component::ParentDir))
        && !bytes.windows(3).any(|w| w == b"/./")
        && !bytes.windows(2).any(|w| w == b"//")
}

fn validate_name(name: &OsStr) -> Result<(), io::Error> {
    if name.is_empty()
        || name == OsStr::new(".")
        || name == OsStr::new("..")
        || name.as_bytes().contains(&b'/')
        || name.as_bytes().contains(&0)
    {
        return Err(io::Error::from(io::ErrorKind::InvalidInput));
    }
    Ok(())
}

fn c_name(name: &OsStr) -> Result<CString, io::Error> {
    CString::new(name.as_bytes()).map_err(|_| io::Error::from(io::ErrorKind::InvalidInput))
}

fn open_at_directory(parent: &File, name: &OsStr) -> io::Result<File> {
    let name = c_name(name)?;
    let fd = unsafe {
        libc::openat(
            parent.as_raw_fd(),
            name.as_ptr(),
            libc::O_RDONLY | libc::O_DIRECTORY | libc::O_NOFOLLOW | libc::O_CLOEXEC,
        )
    };
    if fd < 0 {
        return Err(io::Error::last_os_error());
    }
    Ok(unsafe { File::from_raw_fd(fd) })
}

fn stat_at(parent: &File, name: &OsStr) -> io::Result<libc::stat> {
    validate_name(name)?;
    let name = c_name(name)?;
    let mut stat: libc::stat = unsafe { std::mem::zeroed() };
    let result = unsafe {
        libc::fstatat(
            parent.as_raw_fd(),
            name.as_ptr(),
            &mut stat,
            libc::AT_SYMLINK_NOFOLLOW,
        )
    };
    if result == 0 {
        Ok(stat)
    } else {
        Err(io::Error::last_os_error())
    }
}

fn fsync_directory(file: &File) -> io::Result<()> {
    // Call the raw fd directly: the name swap is only durable when the parent
    // directory entry is synced. APFS supports directory fsync.
    let result = unsafe { libc::fsync(file.as_raw_fd()) };
    if result == 0 {
        Ok(())
    } else {
        Err(io::Error::last_os_error())
    }
}

fn parent_failure_kind(error: &io::Error) -> SwapFailureKind {
    match error.kind() {
        io::ErrorKind::PermissionDenied => SwapFailureKind::ParentUnsafe,
        _ => SwapFailureKind::ParentUnavailable,
    }
}

fn staging_failure_kind(error: &io::Error) -> SwapFailureKind {
    match error.kind() {
        io::ErrorKind::PermissionDenied => SwapFailureKind::StagingUnsafe,
        _ => SwapFailureKind::StagingUnavailable,
    }
}

/// Rewrite a path-recheck kind into the staging vocabulary: the same recheck
/// runs for either parent, but a staging failure must not be reported as an
/// installed-parent failure.
fn staging_failure_kind_from_swap(kind: SwapFailureKind) -> SwapFailureKind {
    match kind {
        SwapFailureKind::ParentUnsafe => SwapFailureKind::StagingUnsafe,
        SwapFailureKind::ParentChanged => SwapFailureKind::StagingChanged,
        _ => SwapFailureKind::StagingUnavailable,
    }
}

fn map_rename_error(error: &io::Error) -> SwapFailureKind {
    match error.raw_os_error() {
        Some(code) if code == libc::ENOTSUP => SwapFailureKind::Unsupported,
        Some(code) if code == libc::EXDEV => SwapFailureKind::NotSameVolume,
        Some(code) if code == libc::EACCES || code == libc::EPERM => SwapFailureKind::RenameDenied,
        _ => SwapFailureKind::RenameFailed,
    }
}

#[cfg(target_os = "macos")]
const _: () = {
    // Compile-time proof that the expected syscall signature is available.
    let _: unsafe extern "C" fn(c_int, *const c_char, c_int, *const c_char, c_uint) -> c_int =
        libc::renameatx_np;
};

impl fmt::Display for SwapFailure {
    fn fmt(&self, formatter: &mut fmt::Formatter<'_>) -> fmt::Result {
        write!(formatter, "{:?} ({:?})", self.kind, self.state)
    }
}
