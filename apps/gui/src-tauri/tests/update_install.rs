#![cfg(target_os = "macos")]

//! Fixture tests for the private directory-swap primitive and the typed install
//! entry's exchange behavior. Every fixture lives under its own temporary root;
//! no real App, /Applications or user state is touched. The primitive is
//! compiled here only; it is not registered as a Tauri command or reachable
//! from the WebView.
//!
//! The typed entry consumes a `PreparedUpdate`, so this target compiles the
//! download/prepare chain as well. Its end-to-end fixture lives in
//! `tests/update_prepare.rs`, which owns the signed archive fixture; here the
//! chain is compiled to link the entry.

#[path = "../src/error.rs"]
mod error;
#[path = "../src/manager/hash.rs"]
#[allow(dead_code)]
pub(crate) mod hash;
mod manager {
    pub(crate) use crate::hash;
}
#[path = "../src/update/bundle.rs"]
#[allow(dead_code)]
mod bundle;
#[path = "../src/update/extract.rs"]
#[allow(dead_code)]
mod extract;
#[path = "../src/update/github.rs"]
#[allow(dead_code)]
mod github;
#[path = "../src/update/install.rs"]
#[allow(dead_code)]
mod install;
#[path = "../src/update/prepare.rs"]
#[allow(dead_code)]
mod prepare;
#[path = "../src/update/signature.rs"]
#[allow(dead_code)]
mod signature;
#[path = "../src/update/trusted_key.rs"]
mod trusted_key;

use install::{
    directory_identity, exchange_with_sync, parent_identity, swap_directories, DirectoryIdentity,
    ObservedEntry, SwapRequest, SwapState,
};
use std::{
    ffi::{OsStr, OsString},
    fs::{self, Permissions},
    io,
    os::unix::fs::{symlink, MetadataExt, PermissionsExt},
    path::{Path, PathBuf},
    process::Command,
};
use tempfile::TempDir;

struct Fixture {
    _root: TempDir,
    base: PathBuf,
    parent: PathBuf,
    installed: OsString,
    staged: OsString,
    parent_before: DirectoryIdentity,
    installed_before: DirectoryIdentity,
    staged_before: DirectoryIdentity,
}

fn write_bundle(parent: &Path, name: &OsStr, marker: &str) {
    let path = parent.join(name);
    fs::create_dir(&path).unwrap();
    fs::set_permissions(&path, Permissions::from_mode(0o700)).unwrap();
    fs::create_dir(path.join("Contents")).unwrap();
    fs::write(
        path.join("Contents").join("Info.plist"),
        format!("<plist>{marker}</plist>"),
    )
    .unwrap();
    fs::write(path.join(format!("{marker}.marker")), marker.as_bytes()).unwrap();
}

fn make_fixture() -> Fixture {
    let root = tempfile::tempdir().unwrap();
    let base = fs::canonicalize(root.path()).unwrap();
    let parent = base.join("Applications");
    fs::create_dir(&parent).unwrap();
    fs::set_permissions(&parent, Permissions::from_mode(0o700)).unwrap();
    let installed = OsString::from("Sluice.app");
    let staged = OsString::from("Sluice-staged.app");
    write_bundle(&parent, &installed, "A");
    write_bundle(&parent, &staged, "B");
    let parent_before = directory_identity(&base, OsStr::new("Applications")).unwrap();
    let installed_before = directory_identity(&parent, &installed).unwrap();
    let staged_before = directory_identity(&parent, &staged).unwrap();
    Fixture {
        _root: root,
        base,
        parent,
        installed,
        staged,
        parent_before,
        installed_before,
        staged_before,
    }
}

fn request(fixture: &Fixture) -> SwapRequest<'_> {
    SwapRequest {
        parent: &fixture.parent,
        installed: fixture.installed.as_os_str(),
        staged: fixture.staged.as_os_str(),
        expected_parent: fixture.parent_before,
        expected_installed: fixture.installed_before,
        expected_staged: fixture.staged_before,
    }
}

fn request_with<'a>(
    fixture: &'a Fixture,
    installed: &'a OsStr,
    staged: &'a OsStr,
) -> SwapRequest<'a> {
    SwapRequest {
        parent: &fixture.parent,
        installed,
        staged,
        expected_parent: fixture.parent_before,
        expected_installed: fixture.installed_before,
        expected_staged: fixture.staged_before,
    }
}

fn marker(parent: &Path, name: &OsStr, marker: &str) -> bool {
    parent.join(name).join(format!("{marker}.marker")).is_file()
}

fn assert_unchanged(fixture: &Fixture) {
    assert!(marker(&fixture.parent, &fixture.installed, "A"));
    assert!(!marker(&fixture.parent, &fixture.installed, "B"));
    assert!(marker(&fixture.parent, &fixture.staged, "B"));
    assert!(!marker(&fixture.parent, &fixture.staged, "A"));
    assert_eq!(
        directory_identity(&fixture.parent, &fixture.installed).unwrap(),
        fixture.installed_before
    );
    assert_eq!(
        directory_identity(&fixture.parent, &fixture.staged).unwrap(),
        fixture.staged_before
    );
}

fn assert_observed_pre_swap(failure: &install::SwapFailure, fixture: &Fixture) {
    let observed = failure.observed.as_ref().expect("failure observation");
    assert_eq!(observed.parent, Some(fixture.parent_before));
    assert_eq!(
        observed.installed,
        ObservedEntry::Directory(fixture.installed_before)
    );
    assert_eq!(
        observed.staged,
        ObservedEntry::Directory(fixture.staged_before)
    );
}

#[test]
fn swap_moves_candidate_into_place_and_preserves_old_app_at_backup_name() {
    let fixture = make_fixture();
    let receipt = swap_directories(&request(&fixture)).unwrap();
    assert_eq!(receipt.parent, fixture.parent_before);
    assert_eq!(receipt.installed, fixture.installed);
    assert_eq!(receipt.staged, fixture.staged);
    assert_eq!(receipt.installed_before, fixture.installed_before);
    assert_eq!(receipt.staged_before, fixture.staged_before);
    assert_eq!(receipt.installed_after, fixture.staged_before);
    assert_eq!(receipt.staged_after, fixture.installed_before);
    assert!(marker(&fixture.parent, &fixture.installed, "B"));
    assert!(!marker(&fixture.parent, &fixture.installed, "A"));
    assert!(marker(&fixture.parent, &fixture.staged, "A"));
    assert!(!marker(&fixture.parent, &fixture.staged, "B"));
    assert_eq!(
        fs::read_to_string(
            fixture
                .parent
                .join(&fixture.installed)
                .join("Contents")
                .join("Info.plist")
        )
        .unwrap(),
        "<plist>B</plist>"
    );
    assert_eq!(
        fs::read_to_string(
            fixture
                .parent
                .join(&fixture.staged)
                .join("Contents")
                .join("Info.plist")
        )
        .unwrap(),
        "<plist>A</plist>"
    );
    // The receipt is verifiable against disk, not just a copy of the request.
    assert_eq!(
        directory_identity(&fixture.parent, &fixture.installed).unwrap(),
        receipt.installed_after
    );
    assert_eq!(
        directory_identity(&fixture.parent, &fixture.staged).unwrap(),
        receipt.staged_after
    );
}

#[test]
fn wrong_candidate_identity_is_refused_without_changing_either_name() {
    let fixture = make_fixture();
    let mut request = request(&fixture);
    request.expected_staged = fixture.installed_before;
    let failure = swap_directories(&request).unwrap_err();
    assert_eq!(failure.kind, install::SwapFailureKind::EntryChanged);
    assert_eq!(failure.state, SwapState::NotApplied);
    assert_observed_pre_swap(&failure, &fixture);
    assert_unchanged(&fixture);
}

#[test]
fn wrong_installed_identity_is_refused_without_changing_either_name() {
    let fixture = make_fixture();
    let mut request = request(&fixture);
    request.expected_installed = fixture.staged_before;
    let failure = swap_directories(&request).unwrap_err();
    assert_eq!(failure.kind, install::SwapFailureKind::EntryChanged);
    assert_eq!(failure.state, SwapState::NotApplied);
    assert_observed_pre_swap(&failure, &fixture);
    assert_unchanged(&fixture);
}

#[test]
fn wrong_parent_identity_is_refused_without_changing_either_name() {
    let fixture = make_fixture();
    let mut request = request(&fixture);
    request.expected_parent = fixture.installed_before;
    let failure = swap_directories(&request).unwrap_err();
    assert_eq!(failure.kind, install::SwapFailureKind::ParentChanged);
    assert_eq!(failure.state, SwapState::NotApplied);
    assert!(failure.observed.is_none());
    assert_unchanged(&fixture);
}

#[test]
fn symlinked_candidate_is_refused_and_the_link_is_not_followed() {
    let fixture = make_fixture();
    let target = OsStr::new("candidate-source.app");
    write_bundle(&fixture.parent, target, "C");
    let target_identity = directory_identity(&fixture.parent, target).unwrap();
    fs::remove_dir_all(fixture.parent.join(&fixture.staged)).unwrap();
    symlink("candidate-source.app", fixture.parent.join(&fixture.staged)).unwrap();
    let mut request = request(&fixture);
    request.expected_staged = target_identity;
    let failure = swap_directories(&request).unwrap_err();
    assert_eq!(failure.kind, install::SwapFailureKind::NotDirectory);
    assert_eq!(failure.state, SwapState::NotApplied);
    let observed = failure.observed.as_ref().unwrap();
    assert_eq!(
        observed.installed,
        ObservedEntry::Directory(fixture.installed_before)
    );
    assert_eq!(observed.staged, ObservedEntry::NotDirectory);
    assert!(marker(&fixture.parent, &fixture.installed, "A"));
    assert!(marker(&fixture.parent, target, "C"));
    assert!(fs::symlink_metadata(fixture.parent.join(&fixture.staged))
        .unwrap()
        .file_type()
        .is_symlink());
}

#[test]
fn symlinked_installed_app_is_refused_and_the_link_is_not_followed() {
    let fixture = make_fixture();
    let target = OsStr::new("installed-source.app");
    write_bundle(&fixture.parent, target, "C");
    let target_identity = directory_identity(&fixture.parent, target).unwrap();
    fs::remove_dir_all(fixture.parent.join(&fixture.installed)).unwrap();
    symlink(
        "installed-source.app",
        fixture.parent.join(&fixture.installed),
    )
    .unwrap();
    let mut request = request(&fixture);
    request.expected_installed = target_identity;
    let failure = swap_directories(&request).unwrap_err();
    assert_eq!(failure.kind, install::SwapFailureKind::NotDirectory);
    assert_eq!(failure.state, SwapState::NotApplied);
    let observed = failure.observed.as_ref().unwrap();
    assert_eq!(observed.installed, ObservedEntry::NotDirectory);
    assert_eq!(
        observed.staged,
        ObservedEntry::Directory(fixture.staged_before)
    );
    assert!(marker(&fixture.parent, &fixture.staged, "B"));
    assert!(marker(&fixture.parent, target, "C"));
    assert!(
        fs::symlink_metadata(fixture.parent.join(&fixture.installed))
            .unwrap()
            .file_type()
            .is_symlink()
    );
}

#[test]
fn a_non_directory_candidate_is_refused_without_copy_or_delete() {
    let fixture = make_fixture();
    fs::remove_dir_all(fixture.parent.join(&fixture.staged)).unwrap();
    fs::write(fixture.parent.join(&fixture.staged), b"not a bundle").unwrap();
    let failure = swap_directories(&request(&fixture)).unwrap_err();
    assert_eq!(failure.kind, install::SwapFailureKind::NotDirectory);
    assert_eq!(failure.state, SwapState::NotApplied);
    let observed = failure.observed.as_ref().unwrap();
    assert_eq!(
        observed.installed,
        ObservedEntry::Directory(fixture.installed_before)
    );
    assert_eq!(observed.staged, ObservedEntry::NotDirectory);
    assert!(marker(&fixture.parent, &fixture.installed, "A"));
    assert_eq!(
        fs::read(fixture.parent.join(&fixture.staged)).unwrap(),
        b"not a bundle"
    );
}

#[test]
fn a_missing_candidate_is_reported_as_missing_and_keeps_the_installed_app() {
    let fixture = make_fixture();
    fs::remove_dir_all(fixture.parent.join(&fixture.staged)).unwrap();
    let failure = swap_directories(&request(&fixture)).unwrap_err();
    assert_eq!(failure.kind, install::SwapFailureKind::EntryUnavailable);
    assert_eq!(failure.state, SwapState::NotApplied);
    let observed = failure.observed.as_ref().unwrap();
    assert_eq!(
        observed.installed,
        ObservedEntry::Directory(fixture.installed_before)
    );
    assert_eq!(observed.staged, ObservedEntry::Missing);
    assert!(marker(&fixture.parent, &fixture.installed, "A"));
}

#[test]
fn a_group_writable_candidate_is_unsafe_and_is_not_installed() {
    let fixture = make_fixture();
    fs::set_permissions(
        fixture.parent.join(&fixture.staged),
        Permissions::from_mode(0o770),
    )
    .unwrap();
    let failure = swap_directories(&request(&fixture)).unwrap_err();
    assert_eq!(failure.kind, install::SwapFailureKind::EntryUnsafe);
    assert_eq!(failure.state, SwapState::NotApplied);
    let observed = failure.observed.as_ref().unwrap();
    assert!(matches!(observed.staged, ObservedEntry::UnsafeDirectory(_)));
    assert!(marker(&fixture.parent, &fixture.installed, "A"));
    assert!(marker(&fixture.parent, &fixture.staged, "B"));
}

#[test]
fn an_acl_write_grant_on_an_owner_only_candidate_is_unsafe_and_is_not_installed() {
    let fixture = make_fixture();
    let candidate = fixture.parent.join(&fixture.staged);
    // Mode 0700 alone looks safe; the extended ACL is the only evidence that
    // another principal may add entries.
    let status = Command::new("/bin/chmod")
        .arg("+a")
        .arg("everyone allow add_file")
        .arg(&candidate)
        .status()
        .expect("/bin/chmod must be available to build the fixture ACL");
    assert!(status.success());
    assert_eq!(
        fs::metadata(&candidate).unwrap().mode() & 0o777,
        0o700,
        "the ACL must not change the mode bits"
    );

    let failure = swap_directories(&request(&fixture)).unwrap_err();
    assert_eq!(failure.kind, install::SwapFailureKind::EntryUnsafe);
    assert_eq!(failure.state, SwapState::NotApplied);
    let observed = failure.observed.as_ref().unwrap();
    assert!(matches!(observed.staged, ObservedEntry::UnsafeDirectory(_)));
    assert_unchanged(&fixture);

    // Clear every ACL entry so the temporary directory is left as it was
    // created.
    let status = Command::new("/bin/chmod")
        .arg("-N")
        .arg(&candidate)
        .status()
        .expect("/bin/chmod must be available to clean the fixture ACL");
    assert!(status.success());
}

#[test]
fn case_insensitive_aliases_are_refused_before_the_syscall() {
    let fixture = make_fixture();
    let alias = OsString::from("MODELROUTER.APP");
    if fs::symlink_metadata(fixture.parent.join(&alias)).is_err() {
        // The fixture volume is case-sensitive; no alias can be formed.
        return;
    }
    // The volume folds case, so this spelling resolves to the same entry as
    // `fixture.installed` even though the staged fixture name is gone.
    fs::remove_dir_all(fixture.parent.join(&fixture.staged)).unwrap();
    let mut request = request(&fixture);
    request.staged = alias.as_os_str();
    request.expected_staged = fixture.installed_before;
    let failure = swap_directories(&request).unwrap_err();
    assert_eq!(failure.kind, install::SwapFailureKind::InvalidRequest);
    assert_eq!(failure.state, SwapState::NotApplied);
    let observed = failure.observed.as_ref().unwrap();
    assert_eq!(
        observed.installed,
        ObservedEntry::Directory(fixture.installed_before)
    );
    assert_eq!(
        observed.staged,
        ObservedEntry::Directory(fixture.installed_before)
    );
    assert!(marker(&fixture.parent, &fixture.installed, "A"));
    assert!(!fixture.parent.join(&fixture.staged).exists());
}

#[test]
fn a_post_swap_sync_failure_reports_the_exchange_as_applied() {
    let fixture = make_fixture();
    let failure = exchange_with_sync(&request(&fixture), |_| {
        Err(io::Error::other("injected sync failure"))
    })
    .unwrap_err();
    assert_eq!(failure.kind, install::SwapFailureKind::SyncFailed);
    assert_eq!(failure.state, SwapState::Applied);
    let observed = failure.observed.as_ref().unwrap();
    assert_eq!(observed.parent, Some(fixture.parent_before));
    assert_eq!(
        observed.installed,
        ObservedEntry::Directory(fixture.staged_before)
    );
    assert_eq!(
        observed.staged,
        ObservedEntry::Directory(fixture.installed_before)
    );
    // The real syscall ran, so disk now holds the exchanged bundles.
    assert!(marker(&fixture.parent, &fixture.installed, "B"));
    assert!(marker(&fixture.parent, &fixture.staged, "A"));
}

#[test]
fn a_post_sync_name_change_is_not_reported_as_a_receipt() {
    let fixture = make_fixture();
    let parent = fixture.parent.clone();
    let staged = fixture.staged.clone();
    let failure = exchange_with_sync(&request(&fixture), move |_| {
        // The exchange happened and the path still binds this parent, but the
        // backup name is a different directory at the final observation.
        fs::remove_dir_all(parent.join(&staged)).unwrap();
        fs::create_dir(parent.join(&staged)).unwrap();
        fs::set_permissions(parent.join(&staged), Permissions::from_mode(0o700)).unwrap();
        Ok(())
    })
    .unwrap_err();
    assert_eq!(failure.kind, install::SwapFailureKind::VerificationFailed);
    assert_eq!(failure.state, SwapState::Uncertain);
    let observed = failure.observed.as_ref().unwrap();
    assert_eq!(observed.parent, Some(fixture.parent_before));
    assert_eq!(
        observed.installed,
        ObservedEntry::Directory(fixture.staged_before)
    );
    assert!(matches!(
        observed.staged,
        ObservedEntry::Directory(identity) if identity != fixture.installed_before
    ));
    assert!(marker(&fixture.parent, &fixture.installed, "B"));
}

#[test]
fn losing_the_parent_path_after_the_swap_is_reported_as_uncertain() {
    let fixture = make_fixture();
    let parent = fixture.parent.clone();
    let moved = fixture.base.join("Applications-moved");
    let moved_for_closure = moved.clone();
    let failure = exchange_with_sync(&request(&fixture), move |_| {
        // Replace the path the caller will re-open, after the real exchange.
        fs::rename(&parent, &moved_for_closure).unwrap();
        Ok(())
    })
    .unwrap_err();
    assert_eq!(failure.kind, install::SwapFailureKind::ParentUnavailable);
    assert_eq!(failure.state, SwapState::Uncertain);
    let observed = failure.observed.as_ref().unwrap();
    assert_eq!(
        observed.installed,
        ObservedEntry::Directory(fixture.staged_before)
    );
    assert_eq!(
        observed.staged,
        ObservedEntry::Directory(fixture.installed_before)
    );
    // The bound descriptor did exchange both names even though the path moved.
    assert!(marker(&moved, &fixture.installed, "B"));
    assert!(marker(&moved, &fixture.staged, "A"));
}

#[test]
fn names_must_be_distinct_single_components() {
    let fixture = make_fixture();
    for (installed, staged) in [
        ("", "Sluice-staged.app"),
        (".", "Sluice-staged.app"),
        ("..", "Sluice-staged.app"),
        ("Sluice.app", ""),
        ("a/b", "Sluice-staged.app"),
        ("Sluice.app", "../Sluice-staged.app"),
        ("/Sluice.app", "Sluice-staged.app"),
    ] {
        let installed = OsString::from(installed);
        let staged = OsString::from(staged);
        let failure = swap_directories(&request_with(&fixture, &installed, &staged)).unwrap_err();
        assert_eq!(failure.kind, install::SwapFailureKind::InvalidRequest);
        assert_eq!(failure.state, SwapState::NotApplied);
        assert!(failure.observed.is_none());
        assert_unchanged(&fixture);
    }
    let failure = swap_directories(&request_with(
        &fixture,
        fixture.installed.as_os_str(),
        fixture.installed.as_os_str(),
    ))
    .unwrap_err();
    assert_eq!(failure.kind, install::SwapFailureKind::InvalidRequest);
    assert_eq!(failure.state, SwapState::NotApplied);
    assert_unchanged(&fixture);
}

#[test]
fn relative_or_dotted_parent_paths_are_refused() {
    let fixture = make_fixture();
    let relative = Path::new("Applications");
    let mut relative_request = request(&fixture);
    relative_request.parent = relative;
    let failure = swap_directories(&relative_request).unwrap_err();
    assert_eq!(failure.kind, install::SwapFailureKind::InvalidRequest);
    assert_eq!(failure.state, SwapState::NotApplied);
    assert!(failure.observed.is_none());

    let dotted = fixture.parent.join("..").join("Applications");
    let mut dotted_request = request(&fixture);
    dotted_request.parent = &dotted;
    let failure = swap_directories(&dotted_request).unwrap_err();
    assert_eq!(failure.kind, install::SwapFailureKind::InvalidRequest);
    assert_eq!(failure.state, SwapState::NotApplied);
    assert_unchanged(&fixture);
}

#[test]
fn a_group_writable_ancestor_of_the_parent_is_refused() {
    let fixture = make_fixture();
    fs::set_permissions(&fixture.base, Permissions::from_mode(0o777)).unwrap();
    let identity_error = parent_identity(&fixture.parent).unwrap_err();
    assert_eq!(identity_error.kind(), io::ErrorKind::PermissionDenied);
    let result = swap_directories(&request(&fixture));
    fs::set_permissions(&fixture.base, Permissions::from_mode(0o700)).unwrap();
    let failure = result.unwrap_err();
    assert_eq!(failure.kind, install::SwapFailureKind::ParentUnsafe);
    assert_eq!(failure.state, SwapState::NotApplied);
    assert!(failure.observed.is_none());
    assert_unchanged(&fixture);
}

#[test]
fn parent_identity_is_bound_through_the_directory_itself() {
    let fixture = make_fixture();
    assert_eq!(
        parent_identity(&fixture.parent).unwrap(),
        fixture.parent_before
    );
    // Same directory reached through its own path rather than one of its
    // children; a child identity must not be usable as the parent identity.
    assert_eq!(
        parent_identity(&fixture.parent).unwrap(),
        directory_identity(&fixture.base, OsStr::new("Applications")).unwrap()
    );
    assert_ne!(
        parent_identity(&fixture.parent).unwrap(),
        fixture.installed_before
    );
}

#[test]
fn a_symlinked_parent_path_is_refused() {
    let fixture = make_fixture();
    let link = fixture.base.join("Applications-link");
    symlink("Applications", &link).unwrap();
    let mut request = request(&fixture);
    request.parent = &link;
    let failure = swap_directories(&request).unwrap_err();
    assert_eq!(failure.kind, install::SwapFailureKind::ParentUnavailable);
    assert_eq!(failure.state, SwapState::NotApplied);
    assert!(failure.observed.is_none());
    assert_unchanged(&fixture);
}

#[test]
fn an_acl_write_grant_on_the_parent_is_refused() {
    let fixture = make_fixture();
    let status = Command::new("/bin/chmod")
        .arg("+a")
        .arg("everyone allow add_file")
        .arg(&fixture.parent)
        .status()
        .expect("/bin/chmod must be available to build the fixture ACL");
    assert!(status.success());
    assert_eq!(
        fs::metadata(&fixture.parent).unwrap().mode() & 0o777,
        0o700,
        "the ACL must not change the mode bits"
    );
    let identity = parent_identity(&fixture.parent).unwrap_err();
    assert_eq!(identity.kind(), io::ErrorKind::PermissionDenied);
    let result = swap_directories(&request(&fixture));
    let status = Command::new("/bin/chmod")
        .arg("-N")
        .arg(&fixture.parent)
        .status()
        .expect("/bin/chmod must be available to clean the fixture ACL");
    assert!(status.success());
    let failure = result.unwrap_err();
    assert_eq!(failure.kind, install::SwapFailureKind::ParentUnsafe);
    assert_eq!(failure.state, SwapState::NotApplied);
    assert!(failure.observed.is_none());
    assert_unchanged(&fixture);
}

#[test]
fn an_acl_write_grant_on_an_ancestor_is_refused() {
    let fixture = make_fixture();
    let status = Command::new("/bin/chmod")
        .arg("+a")
        .arg("everyone allow add_file")
        .arg(&fixture.base)
        .status()
        .expect("/bin/chmod must be available to build the fixture ACL");
    assert!(status.success());
    let identity = parent_identity(&fixture.parent).unwrap_err();
    assert_eq!(identity.kind(), io::ErrorKind::PermissionDenied);
    let result = swap_directories(&request(&fixture));
    let status = Command::new("/bin/chmod")
        .arg("-N")
        .arg(&fixture.base)
        .status()
        .expect("/bin/chmod must be available to clean the fixture ACL");
    assert!(status.success());
    let failure = result.unwrap_err();
    assert_eq!(failure.kind, install::SwapFailureKind::ParentUnsafe);
    assert_eq!(failure.state, SwapState::NotApplied);
    assert!(failure.observed.is_none());
    assert_unchanged(&fixture);
}

#[test]
fn a_group_writable_parent_is_refused() {
    let fixture = make_fixture();
    fs::set_permissions(&fixture.parent, Permissions::from_mode(0o770)).unwrap();
    let result = swap_directories(&request(&fixture));
    fs::set_permissions(&fixture.parent, Permissions::from_mode(0o700)).unwrap();
    let failure = result.unwrap_err();
    assert_eq!(failure.kind, install::SwapFailureKind::ParentUnsafe);
    assert_eq!(failure.state, SwapState::NotApplied);
    assert!(failure.observed.is_none());
    assert_unchanged(&fixture);
}

// ---------------------------------------------------------------------------
// Supported install locations and the two-parent install exchange.
//
// The system `/Applications` location is exercised only through the pure policy
// function with synthetic facts: no test writes to the real directory. The
// exchange itself runs entirely between two temporary parents, using a fixture
// home so the user location is `fixture_home/Applications`.
// ---------------------------------------------------------------------------

fn facts(uid: u32, gid: u32, mode: u32) -> install::DirectoryFacts {
    install::DirectoryFacts {
        uid,
        gid,
        mode: libc::S_IFDIR as u32 | mode,
    }
}

fn policy(
    path: &str,
    home: &str,
    facts: install::DirectoryFacts,
    uid: u32,
) -> Option<install::InstallLocation> {
    install::supported_install_location(Path::new(path), Path::new(home), facts, uid)
}

#[test]
fn the_system_location_accepts_a_root_owned_administrative_directory() {
    let system = "/Applications";
    let home = "/Users/example";
    // The stock macOS shape: root:admin, group writable, no world write.
    assert_eq!(
        policy(system, home, facts(0, 80, 0o775), 501),
        Some(install::InstallLocation::System)
    );
    // wheel is the other administrative group.
    assert_eq!(
        policy(system, home, facts(0, 0, 0o775), 501),
        Some(install::InstallLocation::System)
    );
    // A root directory nobody can group-write is still safe.
    assert_eq!(
        policy(system, home, facts(0, 20, 0o755), 501),
        Some(install::InstallLocation::System)
    );
}

#[test]
fn the_system_location_refuses_untrusted_ownership_or_writes() {
    let system = "/Applications";
    let home = "/Users/{{USERNAME_7ufp3paozf7pth3shpihmww7dq}}";
    // Group write through a non-administrative group is outside the trust.
    assert_eq!(policy(system, home, facts(0, 20, 0o775), 501), None);
    // World write is never acceptable, even for root.
    assert_eq!(policy(system, home, facts(0, 80, 0o777), 501), None);
    // Not root-owned.
    assert_eq!(policy(system, home, facts(501, 80, 0o775), 501), None);
    // A different path with the same facts is still not the system location.
    assert_eq!(
        policy("/Applications-copy", home, facts(0, 80, 0o775), 501),
        None
    );
    assert_eq!(
        policy("/System/Applications", home, facts(0, 80, 0o775), 501),
        None
    );
}

#[test]
fn the_user_location_is_only_the_current_users_owner_only_applications_directory() {
    let home = "/Users/example";
    let user = "/Users/example/Applications";
    assert_eq!(
        policy(user, home, facts(501, 20, 0o700), 501),
        Some(install::InstallLocation::User)
    );
    // Group or world write allows another principal to mutate the location.
    assert_eq!(policy(user, home, facts(501, 20, 0o770), 501), None);
    assert_eq!(policy(user, home, facts(501, 20, 0o757), 501), None);
    // Owned by somebody else.
    assert_eq!(policy(user, home, facts(502, 20, 0o700), 501), None);
    // Not exactly the {{USERNAME}} under this home.
    assert_eq!(
        policy("/Users/example/Downloads", home, facts(501, 20, 0o700), 501),
        None
    );
    assert_eq!(
        policy("/tmp/Applications", home, facts(501, 20, 0o700), 501),
        None
    );
    // The system path is not the user location even with matching facts.
    assert_eq!(
        policy("/Applications", home, facts(501, 20, 0o700), 501),
        None
    );
    // Home must be a canonical absolute path.
    assert_eq!(
        policy(
            "/Users/example/Applications",
            "",
            facts(501, 20, 0o700),
            501
        ),
        None
    );
    assert_eq!(
        policy(
            "/Users/example/../Applications",
            home,
            facts(501, 20, 0o700),
            501
        ),
        None
    );
}

struct InstallFixture {
    _root: TempDir,
    home: PathBuf,
    applications: PathBuf,
    staging: PathBuf,
    installed: OsString,
    staged: OsString,
    applications_before: DirectoryIdentity,
    staging_before: DirectoryIdentity,
    installed_before: DirectoryIdentity,
    staged_before: DirectoryIdentity,
}

fn make_install_fixture() -> InstallFixture {
    let root = tempfile::tempdir().unwrap();
    let base = fs::canonicalize(root.path()).unwrap();
    let home = base.join("home");
    fs::create_dir(&home).unwrap();
    fs::set_permissions(&home, Permissions::from_mode(0o700)).unwrap();
    let applications = home.join("Applications");
    fs::create_dir(&applications).unwrap();
    fs::set_permissions(&applications, Permissions::from_mode(0o700)).unwrap();
    let staging = base.join("staging");
    fs::create_dir(&staging).unwrap();
    fs::set_permissions(&staging, Permissions::from_mode(0o700)).unwrap();
    let installed = OsString::from("Sluice.app");
    let staged = OsString::from("Sluice.app");
    write_bundle(&applications, &installed, "A");
    write_bundle(&staging, &staged, "B");
    let applications_before = parent_identity(&applications).unwrap();
    let staging_before = parent_identity(&staging).unwrap();
    let installed_before = directory_identity(&applications, &installed).unwrap();
    let staged_before = directory_identity(&staging, &staged).unwrap();
    InstallFixture {
        _root: root,
        home,
        applications,
        staging,
        installed,
        staged,
        applications_before,
        staging_before,
        installed_before,
        staged_before,
    }
}

fn install_request(fixture: &InstallFixture) -> install::InstallRequest<'_> {
    install::InstallRequest {
        applications: &fixture.applications,
        installed: fixture.installed.as_os_str(),
        staging: &fixture.staging,
        staged: fixture.staged.as_os_str(),
        expected_location: install::InstallLocation::User,
        expected_applications: fixture.applications_before,
        expected_installed: fixture.installed_before,
        expected_staging: fixture.staging_before,
        expected_staged: fixture.staged_before,
    }
}

fn install(
    fixture: &InstallFixture,
    request: &install::InstallRequest<'_>,
) -> Result<install::InstallReceipt, install::SwapFailure> {
    install::install_with_sync(request, &fixture.home, |_, _| Ok(()))
}

fn assert_install_unchanged(fixture: &InstallFixture) {
    assert!(marker(&fixture.applications, &fixture.installed, "A"));
    assert!(!marker(&fixture.applications, &fixture.installed, "B"));
    assert!(marker(&fixture.staging, &fixture.staged, "B"));
    assert!(!marker(&fixture.staging, &fixture.staged, "A"));
    assert_eq!(
        directory_identity(&fixture.applications, &fixture.installed).unwrap(),
        fixture.installed_before
    );
    assert_eq!(
        directory_identity(&fixture.staging, &fixture.staged).unwrap(),
        fixture.staged_before
    );
}

#[test]
fn install_exchanges_the_candidate_between_private_parents_and_keeps_the_old_app_as_backup() {
    let fixture = make_install_fixture();
    let request = install_request(&fixture);
    let receipt = install(&fixture, &request).unwrap();
    assert_eq!(receipt.location, install::InstallLocation::User);
    assert_eq!(receipt.applications, fixture.applications_before);
    assert_eq!(receipt.staging, fixture.staging_before);
    assert_eq!(receipt.installed, fixture.installed);
    assert_eq!(receipt.staged, fixture.staged);
    assert_eq!(receipt.installed_before, fixture.installed_before);
    assert_eq!(receipt.staged_before, fixture.staged_before);
    assert_eq!(receipt.installed_after, fixture.staged_before);
    assert_eq!(receipt.staged_after, fixture.installed_before);
    // The candidate is now the installed App.
    assert!(marker(&fixture.applications, &fixture.installed, "B"));
    assert!(!marker(&fixture.applications, &fixture.installed, "A"));
    assert_eq!(
        directory_identity(&fixture.applications, &fixture.installed).unwrap(),
        receipt.installed_after
    );
    // The previous App is preserved under the staged name, inside staging.
    assert!(marker(&fixture.staging, &fixture.staged, "A"));
    assert!(!marker(&fixture.staging, &fixture.staged, "B"));
    assert_eq!(
        directory_identity(&fixture.staging, &fixture.staged).unwrap(),
        receipt.staged_after
    );
}

#[test]
fn install_refuses_a_wrong_pinned_target_identity_without_changing_either_name() {
    let fixture = make_install_fixture();
    let mut request = install_request(&fixture);
    request.expected_installed = fixture.staged_before;
    let failure = install(&fixture, &request).unwrap_err();
    assert_eq!(failure.kind, install::SwapFailureKind::EntryChanged);
    assert_eq!(failure.state, SwapState::NotApplied);
    let observed = failure.observed.as_ref().unwrap();
    assert_eq!(observed.parent, Some(fixture.applications_before));
    assert_eq!(observed.staging_parent, Some(fixture.staging_before));
    assert_eq!(
        observed.installed,
        ObservedEntry::Directory(fixture.installed_before)
    );
    assert_eq!(
        observed.staged,
        ObservedEntry::Directory(fixture.staged_before)
    );
    assert_install_unchanged(&fixture);
}

#[test]
fn install_refuses_a_wrong_pinned_candidate_identity_without_changing_either_name() {
    let fixture = make_install_fixture();
    let mut request = install_request(&fixture);
    request.expected_staged = fixture.installed_before;
    let failure = install(&fixture, &request).unwrap_err();
    assert_eq!(failure.kind, install::SwapFailureKind::EntryChanged);
    assert_eq!(failure.state, SwapState::NotApplied);
    assert_install_unchanged(&fixture);
}

#[test]
fn install_refuses_a_wrong_pinned_applications_identity() {
    let fixture = make_install_fixture();
    let mut request = install_request(&fixture);
    request.expected_applications = fixture.staging_before;
    let failure = install(&fixture, &request).unwrap_err();
    assert_eq!(failure.kind, install::SwapFailureKind::ParentChanged);
    assert_eq!(failure.state, SwapState::NotApplied);
    assert!(failure.observed.is_none());
    assert_install_unchanged(&fixture);
}

#[test]
fn install_refuses_a_wrong_pinned_staging_identity() {
    let fixture = make_install_fixture();
    let mut request = install_request(&fixture);
    request.expected_staging = fixture.applications_before;
    let failure = install(&fixture, &request).unwrap_err();
    assert_eq!(failure.kind, install::SwapFailureKind::StagingChanged);
    assert_eq!(failure.state, SwapState::NotApplied);
    assert!(failure.observed.is_none());
    assert_install_unchanged(&fixture);
}

#[test]
fn install_refuses_an_applications_path_outside_the_two_supported_locations() {
    let fixture = make_install_fixture();
    let elsewhere = fixture.home.parent().unwrap().join("elsewhere");
    fs::create_dir(&elsewhere).unwrap();
    fs::set_permissions(&elsewhere, Permissions::from_mode(0o700)).unwrap();
    let applications = elsewhere.join("Applications");
    fs::create_dir(&applications).unwrap();
    fs::set_permissions(&applications, Permissions::from_mode(0o700)).unwrap();
    write_bundle(&applications, &fixture.installed, "A");
    let mut request = install_request(&fixture);
    request.applications = &applications;
    let failure = install(&fixture, &request).unwrap_err();
    assert_eq!(failure.kind, install::SwapFailureKind::LocationUnsupported);
    assert_eq!(failure.state, SwapState::NotApplied);
    assert!(failure.observed.is_none());
    assert!(marker(&applications, &fixture.installed, "A"));
    assert!(marker(&fixture.staging, &fixture.staged, "B"));
}

#[test]
fn install_refuses_a_group_writable_applications_directory() {
    let fixture = make_install_fixture();
    let request = install_request(&fixture);
    fs::set_permissions(&fixture.applications, Permissions::from_mode(0o770)).unwrap();
    let result = install(&fixture, &request);
    fs::set_permissions(&fixture.applications, Permissions::from_mode(0o700)).unwrap();
    let failure = result.unwrap_err();
    assert_eq!(failure.kind, install::SwapFailureKind::ParentUnsafe);
    assert_eq!(failure.state, SwapState::NotApplied);
    assert!(failure.observed.is_none());
    assert_install_unchanged(&fixture);
}

#[test]
fn install_refuses_a_world_writable_applications_directory() {
    let fixture = make_install_fixture();
    let request = install_request(&fixture);
    fs::set_permissions(&fixture.applications, Permissions::from_mode(0o707)).unwrap();
    let result = install(&fixture, &request);
    fs::set_permissions(&fixture.applications, Permissions::from_mode(0o700)).unwrap();
    let failure = result.unwrap_err();
    assert_eq!(failure.kind, install::SwapFailureKind::ParentUnsafe);
    assert_eq!(failure.state, SwapState::NotApplied);
    assert!(failure.observed.is_none());
    assert_install_unchanged(&fixture);
}

#[test]
fn install_refuses_an_acl_write_grant_on_the_applications_directory() {
    let fixture = make_install_fixture();
    let request = install_request(&fixture);
    let status = Command::new("/bin/chmod")
        .arg("+a")
        .arg("everyone allow add_file")
        .arg(&fixture.applications)
        .status()
        .expect("/bin/chmod must be available to build the fixture ACL");
    assert!(status.success());
    let result = install(&fixture, &request);
    let status = Command::new("/bin/chmod")
        .arg("-N")
        .arg(&fixture.applications)
        .status()
        .expect("/bin/chmod must be available to clean the fixture ACL");
    assert!(status.success());
    let failure = result.unwrap_err();
    assert_eq!(failure.kind, install::SwapFailureKind::ParentUnsafe);
    assert_eq!(failure.state, SwapState::NotApplied);
    assert!(failure.observed.is_none());
    assert_install_unchanged(&fixture);
}

#[test]
fn install_refuses_a_staging_directory_that_others_can_enter() {
    let fixture = make_install_fixture();
    fs::set_permissions(&fixture.staging, Permissions::from_mode(0o750)).unwrap();
    let request = install_request(&fixture);
    let result = install(&fixture, &request);
    fs::set_permissions(&fixture.staging, Permissions::from_mode(0o700)).unwrap();
    let failure = result.unwrap_err();
    assert_eq!(failure.kind, install::SwapFailureKind::StagingUnsafe);
    assert_eq!(failure.state, SwapState::NotApplied);
    assert!(failure.observed.is_none());
    assert_install_unchanged(&fixture);
}

#[test]
fn install_refuses_a_group_writable_candidate_in_staging() {
    let fixture = make_install_fixture();
    let request = install_request(&fixture);
    fs::set_permissions(
        fixture.staging.join(&fixture.staged),
        Permissions::from_mode(0o770),
    )
    .unwrap();
    let failure = install(&fixture, &request).unwrap_err();
    assert_eq!(failure.kind, install::SwapFailureKind::EntryUnsafe);
    assert_eq!(failure.state, SwapState::NotApplied);
    let observed = failure.observed.as_ref().unwrap();
    assert!(matches!(observed.staged, ObservedEntry::UnsafeDirectory(_)));
    // Mode changes are part of the identity, so compare names, not identities.
    assert!(marker(&fixture.applications, &fixture.installed, "A"));
    assert!(marker(&fixture.staging, &fixture.staged, "B"));
}

#[test]
fn install_refuses_a_group_writable_installed_app() {
    let fixture = make_install_fixture();
    let request = install_request(&fixture);
    fs::set_permissions(
        fixture.applications.join(&fixture.installed),
        Permissions::from_mode(0o770),
    )
    .unwrap();
    let failure = install(&fixture, &request).unwrap_err();
    assert_eq!(failure.kind, install::SwapFailureKind::EntryUnsafe);
    assert_eq!(failure.state, SwapState::NotApplied);
    let observed = failure.observed.as_ref().unwrap();
    assert!(matches!(
        observed.installed,
        ObservedEntry::UnsafeDirectory(_)
    ));
    // Mode changes are part of the identity, so compare names, not identities.
    assert!(marker(&fixture.applications, &fixture.installed, "A"));
    assert!(marker(&fixture.staging, &fixture.staged, "B"));
}

#[test]
fn install_refuses_a_missing_candidate_and_keeps_the_installed_app() {
    let fixture = make_install_fixture();
    let request = install_request(&fixture);
    fs::remove_dir_all(fixture.staging.join(&fixture.staged)).unwrap();
    let failure = install(&fixture, &request).unwrap_err();
    assert_eq!(failure.kind, install::SwapFailureKind::EntryUnavailable);
    assert_eq!(failure.state, SwapState::NotApplied);
    assert!(marker(&fixture.applications, &fixture.installed, "A"));
}

#[test]
fn install_refuses_a_non_directory_candidate() {
    let fixture = make_install_fixture();
    let request = install_request(&fixture);
    fs::remove_dir_all(fixture.staging.join(&fixture.staged)).unwrap();
    fs::write(fixture.staging.join(&fixture.staged), b"not a bundle").unwrap();
    let failure = install(&fixture, &request).unwrap_err();
    assert_eq!(failure.kind, install::SwapFailureKind::NotDirectory);
    assert_eq!(failure.state, SwapState::NotApplied);
    assert_eq!(
        fs::read(fixture.staging.join(&fixture.staged)).unwrap(),
        b"not a bundle"
    );
    assert!(marker(&fixture.applications, &fixture.installed, "A"));
}

#[test]
fn install_refuses_a_symlinked_staging_parent() {
    let fixture = make_install_fixture();
    let link = fixture.staging.parent().unwrap().join("staging-link");
    symlink("staging", &link).unwrap();
    let mut request = install_request(&fixture);
    request.staging = &link;
    let failure = install(&fixture, &request).unwrap_err();
    assert_eq!(failure.kind, install::SwapFailureKind::StagingUnavailable);
    assert_eq!(failure.state, SwapState::NotApplied);
    assert!(failure.observed.is_none());
    assert_install_unchanged(&fixture);
}

#[test]
fn install_refuses_the_applications_directory_as_its_own_staging_parent() {
    let fixture = make_install_fixture();
    let mut request = install_request(&fixture);
    request.staging = &fixture.applications;
    let failure = install(&fixture, &request).unwrap_err();
    assert_eq!(failure.kind, install::SwapFailureKind::InvalidRequest);
    assert_eq!(failure.state, SwapState::NotApplied);
    assert_install_unchanged(&fixture);
}

#[test]
fn install_requires_the_exact_app_bundle_name() {
    let fixture = make_install_fixture();
    let other = OsString::from("Sluice 2.app");
    let mut request = install_request(&fixture);
    request.installed = &other;
    let failure = install(&fixture, &request).unwrap_err();
    assert_eq!(failure.kind, install::SwapFailureKind::InvalidRequest);
    assert_eq!(failure.state, SwapState::NotApplied);
    assert_install_unchanged(&fixture);
}

#[test]
fn install_refuses_a_location_kind_that_does_not_match_the_path() {
    let fixture = make_install_fixture();
    let mut request = install_request(&fixture);
    request.expected_location = install::InstallLocation::System;
    let failure = install(&fixture, &request).unwrap_err();
    assert_eq!(failure.kind, install::SwapFailureKind::InvalidRequest);
    assert_eq!(failure.state, SwapState::NotApplied);
    assert_install_unchanged(&fixture);
}

#[test]
fn install_production_entry_does_not_trust_a_fixture_path_as_the_users_home() {
    let fixture = make_install_fixture();
    let request = install_request(&fixture);
    // install_app derives the home from the account record, so a temporary
    // `home/Applications` is not a supported location even though the
    // fixture hook would accept it.
    let failure = install::install_app(&request).unwrap_err();
    assert_eq!(failure.kind, install::SwapFailureKind::LocationUnsupported);
    assert_eq!(failure.state, SwapState::NotApplied);
    assert!(failure.observed.is_none());
    assert_install_unchanged(&fixture);
}

#[test]
fn install_reports_a_post_exchange_sync_failure_as_applied() {
    let fixture = make_install_fixture();
    let request = install_request(&fixture);
    let failure = install::install_with_sync(&request, &fixture.home, |_, _| {
        Err(io::Error::other("injected sync failure"))
    })
    .unwrap_err();
    assert_eq!(failure.kind, install::SwapFailureKind::SyncFailed);
    assert_eq!(failure.state, SwapState::Applied);
    let observed = failure.observed.as_ref().unwrap();
    assert_eq!(observed.parent, Some(fixture.applications_before));
    assert_eq!(observed.staging_parent, Some(fixture.staging_before));
    assert_eq!(
        observed.installed,
        ObservedEntry::Directory(fixture.staged_before)
    );
    assert_eq!(
        observed.staged,
        ObservedEntry::Directory(fixture.installed_before)
    );
    // The real syscall ran, so disk now holds the exchanged bundles.
    assert!(marker(&fixture.applications, &fixture.installed, "B"));
    assert!(marker(&fixture.staging, &fixture.staged, "A"));
}

#[test]
fn install_receipt_is_reobserved_after_both_parent_syncs() {
    let fixture = make_install_fixture();
    let request = install_request(&fixture);
    let staging = fixture.staging.clone();
    let staged = fixture.staged.clone();
    let failure = install::install_with_sync(&request, &fixture.home, move |_, _| {
        // Both parents still bind and the installed name still holds the
        // candidate, but the backup name no longer names the verified old App.
        fs::remove_dir_all(staging.join(&staged)).unwrap();
        fs::create_dir(staging.join(&staged)).unwrap();
        fs::set_permissions(staging.join(&staged), Permissions::from_mode(0o700)).unwrap();
        Ok(())
    })
    .unwrap_err();
    assert_eq!(failure.kind, install::SwapFailureKind::VerificationFailed);
    assert_eq!(failure.state, SwapState::Uncertain);
    let observed = failure.observed.as_ref().unwrap();
    assert_eq!(observed.parent, Some(fixture.applications_before));
    assert_eq!(observed.staging_parent, Some(fixture.staging_before));
    assert_eq!(
        observed.installed,
        ObservedEntry::Directory(fixture.staged_before)
    );
    assert!(matches!(
        observed.staged,
        ObservedEntry::Directory(identity) if identity != fixture.installed_before
    ));
    assert!(marker(&fixture.applications, &fixture.installed, "B"));
}

#[test]
fn install_losing_the_applications_path_after_the_exchange_is_uncertain() {
    let fixture = make_install_fixture();
    let request = install_request(&fixture);
    let applications = fixture.applications.clone();
    let moved = fixture.home.join("Applications-moved");
    let moved_for_closure = moved.clone();
    let failure = install::install_with_sync(&request, &fixture.home, |_, _| {
        fs::rename(&applications, &moved_for_closure).unwrap();
        Ok(())
    })
    .unwrap_err();
    assert_eq!(failure.kind, install::SwapFailureKind::ParentUnavailable);
    assert_eq!(failure.state, SwapState::Uncertain);
    assert!(marker(&moved, &fixture.installed, "B"));
    assert!(marker(&fixture.staging, &fixture.staged, "A"));
}

#[test]
fn install_losing_the_staging_path_after_the_exchange_is_uncertain() {
    let fixture = make_install_fixture();
    let request = install_request(&fixture);
    let staging = fixture.staging.clone();
    let moved = fixture.home.parent().unwrap().join("staging-moved");
    let moved_for_closure = moved.clone();
    let failure = install::install_with_sync(&request, &fixture.home, |_, _| {
        fs::rename(&staging, &moved_for_closure).unwrap();
        Ok(())
    })
    .unwrap_err();
    assert_eq!(failure.kind, install::SwapFailureKind::StagingUnavailable);
    assert_eq!(failure.state, SwapState::Uncertain);
    assert!(marker(&fixture.applications, &fixture.installed, "B"));
    assert!(marker(&moved, &fixture.staged, "A"));
}

#[test]
fn install_keeps_an_unsupported_location_refused_without_opening_anything() {
    // `/tmp`-shaped paths are rejected by the pure policy before any descriptor
    // is bound, so even a directory that does not exist is a safe refusal.
    let fixture = make_install_fixture();
    let missing = fixture.home.join("Downloads").join("Sluice");
    let mut request = install_request(&fixture);
    request.applications = &missing;
    let failure = install(&fixture, &request).unwrap_err();
    assert_eq!(failure.kind, install::SwapFailureKind::LocationUnsupported);
    assert_eq!(failure.state, SwapState::NotApplied);
    assert!(failure.observed.is_none());
}

#[test]
fn install_syncs_both_bound_parent_directories() {
    let fixture = make_install_fixture();
    let request = install_request(&fixture);
    let mut synced = Vec::new();
    let receipt = install::install_with_sync(&request, &fixture.home, |applications, staging| {
        for file in [applications, staging] {
            let metadata = file.metadata().unwrap();
            synced.push((metadata.dev(), metadata.ino()));
        }
        Ok(())
    })
    .unwrap();
    assert_eq!(receipt.installed_after, fixture.staged_before);
    let applications_metadata = fs::metadata(&fixture.applications).unwrap();
    let staging_metadata = fs::metadata(&fixture.staging).unwrap();
    assert_eq!(
        synced,
        vec![
            (applications_metadata.dev(), applications_metadata.ino()),
            (staging_metadata.dev(), staging_metadata.ino()),
        ]
    );
}

#[test]
fn install_reports_a_denied_exchange_without_copy_retry_or_escalation() {
    if unsafe { libc::geteuid() } == 0 {
        // Root can rename inside a 0500 directory, so there is no denial to
        // observe.
        return;
    }
    let fixture = make_install_fixture();
    // The policy requires owner-only mutation, not owner write, so this is a
    // supported location whose rename the kernel denies. Re-pin the identity
    // after the mode change because the mode is part of the identity.
    fs::set_permissions(&fixture.applications, Permissions::from_mode(0o500)).unwrap();
    let applications_after_chmod = parent_identity(&fixture.applications).unwrap();
    let installed_after_chmod =
        directory_identity(&fixture.applications, &fixture.installed).unwrap();
    let mut request = install_request(&fixture);
    request.expected_applications = applications_after_chmod;
    request.expected_installed = installed_after_chmod;
    let result = install(&fixture, &request);
    fs::set_permissions(&fixture.applications, Permissions::from_mode(0o700)).unwrap();
    let failure = result.unwrap_err();
    assert_eq!(failure.kind, install::SwapFailureKind::RenameDenied);
    assert_eq!(failure.state, SwapState::NotApplied);
    let observed = failure.observed.as_ref().unwrap();
    assert_eq!(
        observed.installed,
        ObservedEntry::Directory(installed_after_chmod)
    );
    assert_eq!(
        observed.staged,
        ObservedEntry::Directory(fixture.staged_before)
    );
    // Nothing was copied, retried or escalated: both names keep their content.
    assert!(marker(&fixture.applications, &fixture.installed, "A"));
    assert!(marker(&fixture.staging, &fixture.staged, "B"));
}

#[test]
fn the_install_and_bundle_names_are_one_constant() {
    assert_eq!(install::APP_BUNDLE_NAME, bundle::BUNDLE_NAME);
}

#[test]
fn the_running_executable_must_name_the_installed_app_bundle() {
    let app = Path::new("/Applications/Sluice.app");
    assert_eq!(
        install::bundle_of_executable(Path::new(
            "/Applications/Sluice.app/Contents/MacOS/sluice-gui"
        )),
        Some(app)
    );
    // Layout alone names a bundle wherever it lives; the production entry
    // additionally requires it to equal the exact supported install path, so a
    // DMG mount or translocated copy is refused there.
    assert_eq!(
        install::bundle_of_executable(Path::new(
            "/Volumes/Sluice/Sluice.app/Contents/MacOS/sluice-gui"
        )),
        Some(Path::new("/Volumes/Sluice/Sluice.app"))
    );
    for rejected in [
        "/Applications/Sluice.app/Contents/MacOS/router",
        "/Applications/Sluice.app/Contents/MacOS/other",
        "/Applications/Sluice.app/MacOS/sluice-gui",
        "/Applications/Contents/MacOS/sluice-gui",
        "/Applications/Other.app/Contents/MacOS/sluice-gui",
        "Sluice.app/Contents/MacOS/sluice-gui",
        "/Applications/Sluice.app/Contents/MacOS",
    ] {
        assert_eq!(
            install::bundle_of_executable(Path::new(rejected)),
            None,
            "{rejected}"
        );
    }
}

#[test]
fn the_running_bundle_selects_only_the_two_supported_install_locations() {
    let home = Path::new("/Users/example");
    assert_eq!(
        install::running_install_location(Path::new("/Applications/Sluice.app"), home),
        Some(install::InstallLocation::System)
    );
    assert_eq!(
        install::running_install_location(
            Path::new("/Users/example/Applications/Sluice.app"),
            home
        ),
        Some(install::InstallLocation::User)
    );
    for rejected in [
        // Another user's Applications directory.
        Path::new("/Users/testuser/Applications/Sluice.app"),
        // A different App name in a supported directory.
        Path::new("/Applications/Other.app"),
        // Not `/Applications` itself.
        Path::new("/System/Applications/Sluice.app"),
        // DMG mount and translocation.
        Path::new("/Volumes/Sluice/Sluice.app"),
        Path::new("/private/var/folders/x/AppTranslocation/ABC/d/Sluice.app"),
        // Relative path.
        Path::new("Sluice.app"),
    ] {
        assert_eq!(
            install::running_install_location(rejected, home),
            None,
            "{rejected:?}"
        );
    }
    // A relative or dotted home is never the account home.
    for bad_home in [
        Path::new(""),
        Path::new("relative"),
        Path::new("/Users/../x"),
    ] {
        assert_eq!(
            install::running_install_location(
                &bad_home.join("Applications").join("Sluice.app"),
                bad_home
            ),
            None,
            "{bad_home:?}"
        );
    }
}

#[test]
fn install_pins_are_observed_through_the_same_trust_and_install_succeeds() {
    let fixture = make_install_fixture();
    let pins = install::observe_install_pins_with_home(
        &fixture.applications,
        &fixture.installed,
        &fixture.staging,
        &fixture.staged,
        &fixture.home,
    )
    .unwrap();
    assert_eq!(pins.location, install::InstallLocation::User);
    assert_eq!(pins.applications, fixture.applications_before);
    assert_eq!(pins.installed, fixture.installed_before);
    assert_eq!(pins.staging, fixture.staging_before);
    assert_eq!(pins.staged, fixture.staged_before);
    let request = install::InstallRequest {
        applications: &fixture.applications,
        installed: fixture.installed.as_os_str(),
        staging: &fixture.staging,
        staged: fixture.staged.as_os_str(),
        expected_location: pins.location,
        expected_applications: pins.applications,
        expected_installed: pins.installed,
        expected_staging: pins.staging,
        expected_staged: pins.staged,
    };
    let receipt = install(&fixture, &request).unwrap();
    assert_eq!(receipt.installed_after, pins.staged);
    assert_eq!(receipt.staged_after, pins.installed);
    assert!(marker(&fixture.applications, &fixture.installed, "B"));
    assert!(marker(&fixture.staging, &fixture.staged, "A"));
}

#[test]
fn install_pins_refuse_an_unsupported_applications_path() {
    let fixture = make_install_fixture();
    let elsewhere = fixture.home.parent().unwrap().join("elsewhere");
    fs::create_dir(&elsewhere).unwrap();
    let error = install::observe_install_pins_with_home(
        &elsewhere,
        &fixture.installed,
        &fixture.staging,
        &fixture.staged,
        &fixture.home,
    )
    .unwrap_err();
    assert_eq!(error.kind(), io::ErrorKind::InvalidInput);
}

#[test]
fn install_pins_refuse_an_unsafe_installed_bundle() {
    let fixture = make_install_fixture();
    fs::set_permissions(
        fixture.applications.join(&fixture.installed),
        Permissions::from_mode(0o770),
    )
    .unwrap();
    let error = install::observe_install_pins_with_home(
        &fixture.applications,
        &fixture.installed,
        &fixture.staging,
        &fixture.staged,
        &fixture.home,
    )
    .unwrap_err();
    assert_eq!(error.kind(), io::ErrorKind::PermissionDenied);
}

#[test]
fn production_install_pins_use_the_account_home_not_the_request_path() {
    let fixture = make_install_fixture();
    let error = install::observe_install_pins(
        &fixture.applications,
        &fixture.installed,
        &fixture.staging,
        &fixture.staged,
    )
    .unwrap_err();
    assert_eq!(error.kind(), io::ErrorKind::InvalidInput);
}
