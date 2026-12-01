#![cfg(target_os = "macos")]

//! Offline fixture tests for safe extraction of an authenticated updater
//! archive into private staging.
//!
//! One fixture is the exact gzip tar that
//! `scripts/release/updater_artifacts.py::_write_archive` produced for a
//! synthetic `Sluice.app` tree: Python's PAX writer, one sorted root, long
//! paths as local PAX records, regular files, an empty directory and relative
//! symlinks (including a link target longer than the ustar field and a `..`
//! target that stays inside the bundle). It is signed by a disposable throwaway
//! minisign key whose private half is not part of this repository, so the
//! positive path goes through the real `TrustedKey::verify_archive` and the
//! extractor consumes the same descriptor that was hashed.
//!
//! Every other archive here is generated in-test and passed through the
//! extraction seam directly, because an adversarial archive cannot carry an
//! authentic signature. No test touches the installed App, a user home
//! directory, the Keychain or the network: the staging parent is always a fresh
//! `tempfile::TempDir`, and every assertion is made below that temporary root.

#[path = "../src/error.rs"]
mod error;
#[path = "../src/manager/hash.rs"]
pub(crate) mod hash;
mod manager {
    pub(crate) use crate::hash;
}
#[path = "../src/update/extract.rs"]
#[allow(dead_code)]
mod extract;
#[path = "../src/update/signature.rs"]
#[allow(dead_code)]
mod signature;

use error::Code;
use extract::{
    extract_archive_for_test, extract_verified_app, ExtractError, ExtractionLimits, StagedApp,
    BUNDLE_ROOT,
};
use signature::{ExpectedArchive, TrustedKey, VerifiedArchive};
use std::{
    ffi::OsStr,
    fs::{self, File, Permissions},
    io::{Seek, SeekFrom, Write},
    os::{
        fd::AsRawFd,
        unix::{
            ffi::OsStrExt,
            fs::{symlink, MetadataExt, PermissionsExt},
        },
    },
    path::{Path, PathBuf},
    process::Command,
};
use tempfile::{Builder, TempDir};

const ARCHIVE_FILE_NAME: &str = "Sluice-0.1.30-macos-arm64.app.tar.gz";
const ARCHIVE_VERSION: &str = "0.1.30";
const ARCHIVE_LEN: usize = 863;

const PUBLIC_KEY_BASE64: &str = concat!(
    "dW50cnVzdGVkIGNvbW1lbnQ6IG1pbmlzaWduIHB1YmxpYyBrZXkgODhBODhGMjU4NTk2QzRC",
    "QwpSV1NJcUk4bGhaYkV2TkpRR0s4eHI4TDhBM0dhT3pvdmxveTRmVGlUZlhZc01sRGdlTEg1",
    "Qm5GVQo=",
);
const SIGNATURE_BASE64: &str = concat!(
    "dW50cnVzdGVkIGNvbW1lbnQ6IHNpZ25hdHVyZSBmcm9tIHRocm93YXdheSBzbHVpY2UgdGVz",
    "dCBrZXkKUlVTSXFJOGxoWmJFdkxJNk1mNThuNVVpTCsyWSsvVURydDBVMDF5L0tiUUZqYkgz",
    "NEZZZzNOeVlrSVJURFhEM29DSmtFakhWRTEzdGtoQ3lqb0lOUDQzcnJXZTdOaEQ1R0FjPQp0",
    "cnVzdGVkIGNvbW1lbnQ6IHRpbWVzdGFtcDoxNzk1NDI1Nzg0CWZpbGU6U2x1aWNlLTAuMS4z",
    "MC1tYWNvcy1hcm02NC5hcHAudGFyLmd6CXZlcnNpb246MC4xLjMwCkl6bzJUWWpkdWt4Ti8y",
    "QUVSWUkxWVZUSHNUemY4SnpJTGtQTElYU05zWlBsU2s4VEVERUpsTlZLMVdBQ1VYT0pubkVy",
    "NDlxWGpvVUVZeURTYmdzWkNBPT0K",
);
const ARCHIVE_BASE64: &str = concat!(
    "H4sICI1kDmsC/1NsdWljZS0wLjEuMzAtbWFjb3MtYXJtNjQuYXBwLnRhcgDtmltvmzAYhnPd",
    "X8G6a2NsMGhSmq6rVm0X06Z12r0LTmOVGGRMS/79DKSpytZDskAS9Xsv4oDCQXl4Xz4fLtNS",
    "xsLleY5Hfcmzihhr27BtPRq0bavH30nTOGw0gMrCcG0vP3qbunzgf54pI5Qp8O75ExYx4L8r",
    "/heaz8Vdpm+29Cisz9+PCPDfB/6/RGHc6f02Hop/GPqQ/3vI/6coslLHouiXP2VhYP1Pfwtd",
    "yEwV+LzU2t7ahtcH/tviX28O4H/qMxb9i/9m1wf+2+K/AtIzfy8IIP/3mf8Z7pd/SIH/fvNf",
    "vYpxD/wpiyjwPxD+X9U0c/NUPvlqrqGGQfA0f9rlHzDf8veAf+9asXUagkcjEPj/Nf5foxR/",
    "Mf8p6fifBCwE/w/r/yupuF5AAID/X+H/ZYe8r/qfEo/Y/v8Z+H8X/F8s6DYY/3mu/iOMdsf/",
    "WeBD/g+h8Wk1T53b1tcnx8T1jk8n4wb+ZJzI2H7eiMXk/OJTqZJUfK5EXBp+lYoxrvePC6Ol",
    "up4UzWOErks5xstdY9wejtuTwYvlYPz/jcffL7c4C7z+/A9lfgT9/93yf7B07/z9Tv1vy3/K",
    "IP+H0Pt32Bb+uJgd5Ta1zdSZysqUWkBcv13/rzG021P+2/oP8n8P+HNkK8MFSjN1jXKdJWUs",
    "NEqkFrHJ7H5l+4XIzLhBMVcqM2gqDZIKcdT8q3ZTpAlen7/vMQ/W/wwiF7v44w9efRE8Ebqf",
    "a3QYd9t6uL+7/pOScORUwL93kZA5OTezkwGCQInCiATNxfzKHn0nzcz+oDllc/w003Y75xWq",
    "bwjZc2c6cU0FkxKHnf+qHf/xns5/EnTzP2QB1P9DqEbrtI4Em4H/O/4X89wsHgz/X+t/vXXW",
    "/0YerP/YB/6r4V6USnUzVP+Pkqiu/6nrbn0sCvjvYf1P/L/rfwL1/yD1v//Bqa3d9AGgyof8",
    "f5T/Dbb68UAmQ4kQ+RJrz/kf0Miz9T8d4nmE9/8z/Ms84UbU/2QzKVDbdMP8f3b9Z9DN/yjw",
    "Yf5nEHEdz+StcERlNI+NzNT9DJCT80Wa8QRyGQQCgUAgEAgEAoFAIBDokPUH9cp+CgBQAAA=",
);

// --------------------------------------------------------------------------
// Fixture roots and file staging
// --------------------------------------------------------------------------

/// A private staging parent plus a sibling canary tree, all below one
/// temporary root that is removed when the fixture is dropped.
struct Fixture {
    _root: TempDir,
    staging_parent: PathBuf,
    canary: PathBuf,
}

fn new_fixture() -> Fixture {
    let root = Builder::new()
        .prefix("mr-extract-fixture-")
        .tempdir()
        .expect("temporary fixture root");
    let base = fs::canonicalize(root.path()).expect("canonical fixture root");
    let staging_parent = base.join("staging");
    fs::create_dir(&staging_parent).expect("fixture staging parent");
    fs::set_permissions(&staging_parent, Permissions::from_mode(0o700))
        .expect("private staging parent");
    let canary = base.join("canary");
    fs::create_dir(&canary).expect("canary root");
    fs::write(canary.join("sentinel"), b"untouched").expect("canary sentinel");
    Fixture {
        _root: root,
        staging_parent,
        canary,
    }
}

impl Fixture {
    /// Nothing outside the staging directory may ever be created or changed.
    fn assert_untouched(&self, context: &str) {
        let mut names: Vec<_> = fs::read_dir(&self.canary)
            .expect("canary listing")
            .map(|entry| entry.expect("canary entry").file_name())
            .collect();
        names.sort();
        assert_eq!(names, vec![OsStr::new("sentinel")], "{context}");
        assert_eq!(
            fs::read(self.canary.join("sentinel")).expect("canary content"),
            b"untouched",
            "{context}"
        );
    }

    /// The staging parent contains exactly the one private staging directory.
    fn assert_only_staging(&self, staged: &StagedApp, context: &str) {
        let entries: Vec<_> = fs::read_dir(&self.staging_parent)
            .expect("staging listing")
            .map(|entry| entry.expect("staging entry").path())
            .collect();
        assert_eq!(
            entries,
            vec![staged.staging_path().to_path_buf()],
            "{context}"
        );
        assert_eq!(
            fs::canonicalize(staged.staging_path()).expect("canonical staging"),
            staged.staging_path(),
            "{context}: staging path must be canonical"
        );
        assert_eq!(
            staged.staging_path().parent(),
            Some(self.staging_parent.as_path()),
            "{context}"
        );
    }

    /// After a failed extraction the parent must be left with nothing behind.
    fn assert_no_staging_left(&self, context: &str) {
        let names: Vec<_> = fs::read_dir(&self.staging_parent)
            .expect("staging listing")
            .map(|entry| entry.expect("staging entry").file_name())
            .collect();
        assert!(names.is_empty(), "{context}: leftover {names:?}");
    }
}

/// Add one native macOS extended-ACL entry to a fixture directory. The test
/// runs `/bin/chmod` directly, never through a shell, and every caller removes
/// the ACL again before the temporary fixture is dropped.
fn add_acl(path: &Path, entry: &str) {
    let status = Command::new("/bin/chmod")
        .arg("+a")
        .arg(entry)
        .arg(path)
        .status()
        .expect("/bin/chmod must be available to build the fixture ACL");
    assert!(status.success(), "fixture ACL {entry:?} on {path:?}");
}

/// Clear every extended ACL entry so the fixture is left exactly as its owner
/// created it.
fn clear_acl(path: &Path) {
    let status = Command::new("/bin/chmod")
        .arg("-N")
        .arg(path)
        .status()
        .expect("/bin/chmod must be available to clean the fixture ACL");
    assert!(status.success(), "clear fixture ACL on {path:?}");
}

/// Anonymous, already-unlinked descriptor positioned at its first byte, the way
/// `update::signature` hands over a verified archive.
fn staged(bytes: &[u8]) -> File {
    let mut file = tempfile::tempfile().expect("anonymous staging file");
    file.write_all(bytes).expect("stage bytes");
    file.seek(SeekFrom::Start(0)).expect("rewind staged file");
    file
}

fn decode(encoded: &str) -> Vec<u8> {
    use base64::{engine::general_purpose::STANDARD, Engine};
    STANDARD.decode(encoded).expect("fixture base64")
}

fn verified_fixture() -> VerifiedArchive {
    let key = TrustedKey::from_base64(PUBLIC_KEY_BASE64).expect("fixture trusted key");
    let expected =
        ExpectedArchive::new(ARCHIVE_VERSION, ARCHIVE_FILE_NAME).expect("fixture identity");
    key.verify_archive(
        staged(&decode(ARCHIVE_BASE64)),
        SIGNATURE_BASE64.as_bytes(),
        &expected,
    )
    .expect("fixture archive must verify")
}

// --------------------------------------------------------------------------
// A tiny tar/PAX writer for adversarial archives
// --------------------------------------------------------------------------

/// Minimal tar writer: one 512-byte header per member plus zero terminator
/// padding. Writing the bytes here keeps every adversarial shape explicit and
/// independent of the extraction code under test.
#[derive(Default)]
struct Tar {
    bytes: Vec<u8>,
}

impl Tar {
    fn new() -> Self {
        Self::default()
    }

    /// Append a member of the given typeflag with an explicit mode and link.
    fn member(&mut self, name: &[u8], kind: u8, mode: u32, link: &[u8], data: &[u8]) {
        self.bytes
            .extend_from_slice(&header(name, kind, mode, link, data.len() as u64));
        self.bytes.extend_from_slice(data);
        let padding = (512 - data.len() % 512) % 512;
        self.bytes.extend(std::iter::repeat_n(0_u8, padding));
    }

    fn file(&mut self, name: &[u8], data: &[u8]) {
        self.member(name, b'0', 0o644, b"", data);
    }

    fn directory(&mut self, name: &[u8]) {
        self.member(name, b'5', 0o755, b"", b"");
    }

    fn symlink(&mut self, name: &[u8], target: &[u8]) {
        self.member(name, b'2', 0o755, target, b"");
    }

    /// A local PAX header carrying the given records for the next member.
    fn pax(&mut self, records: &[&[u8]]) {
        let mut payload = Vec::new();
        for record in records {
            payload.extend_from_slice(record);
        }
        self.member(b"././@PaxHeader", b'x', 0, b"", &payload);
    }

    /// Finish with the two zero blocks a tar writer appends, then gzip it.
    fn finish(mut self) -> Vec<u8> {
        self.bytes.extend(std::iter::repeat_n(0_u8, 1024));
        gzip(&self.bytes)
    }

    /// Finish with an arbitrary trailing byte string inside the compressed
    /// stream, for tail and padding tests.
    fn finish_with_tail(mut self, tail: &[u8]) -> Vec<u8> {
        self.bytes.extend(std::iter::repeat_n(0_u8, 1024));
        self.bytes.extend_from_slice(tail);
        gzip(&self.bytes)
    }
}

fn header(name: &[u8], kind: u8, mode: u32, link: &[u8], size: u64) -> [u8; 512] {
    assert!(name.len() <= 100, "header name must fit one block");
    assert!(link.len() <= 100, "header link must fit one block");
    let mut block = [0_u8; 512];
    block[..name.len()].copy_from_slice(name);
    write_octal(&mut block[100..108], u64::from(mode));
    write_octal(&mut block[108..116], 0); // uid
    write_octal(&mut block[116..124], 0); // gid
    write_octal(&mut block[124..136], size);
    write_octal(&mut block[136..148], 0); // mtime
    block[156] = kind;
    block[157..157 + link.len()].copy_from_slice(link);
    block[257..263].copy_from_slice(b"ustar\0");
    block[263..265].copy_from_slice(b"00");
    block[148..156].fill(b' ');
    let checksum: u64 = block.iter().map(|byte| u64::from(*byte)).sum();
    write_checksum(&mut block[148..156], checksum);
    block
}

fn write_octal(field: &mut [u8], value: u64) {
    let width = field.len() - 1;
    let text = format!("{value:0width$o}", width = width);
    field[..width].copy_from_slice(text.as_bytes());
    field[width] = 0;
}

fn write_checksum(field: &mut [u8], checksum: u64) {
    let text = format!("{checksum:06o}");
    field[..6].copy_from_slice(text.as_bytes());
    field[6] = 0;
    field[7] = b' ';
}

/// One `len key=value\n` PAX record, with `len` covering its own digits.
fn pax_record(key: &[u8], value: &[u8]) -> Vec<u8> {
    let body = key.len() + value.len() + 3; // space, '=', newline
    let mut digits = 1;
    loop {
        let total = body + digits;
        let width = total.to_string().len();
        if width == digits {
            let mut record = Vec::new();
            record.extend_from_slice(total.to_string().as_bytes());
            record.push(b' ');
            record.extend_from_slice(key);
            record.push(b'=');
            record.extend_from_slice(value);
            record.push(b'\n');
            return record;
        }
        digits = width;
    }
}

fn gzip(raw: &[u8]) -> Vec<u8> {
    use flate2::{write::GzEncoder, Compression};
    let mut encoder = GzEncoder::new(Vec::new(), Compression::default());
    encoder.write_all(raw).expect("gzip fixture bytes");
    encoder.finish().expect("finish gzip fixture")
}

fn minimal_archive() -> Vec<u8> {
    let mut tar = Tar::new();
    tar.directory(b"Sluice.app/");
    tar.finish()
}

fn run_in(
    bytes: &[u8],
    staging_parent: &Path,
    limits: &ExtractionLimits,
) -> Result<StagedApp, ExtractError> {
    extract_archive_for_test(staged(bytes), bytes.len() as u64, staging_parent, limits)
}

fn run(
    bytes: &[u8],
    fixture: &Fixture,
    limits: &ExtractionLimits,
) -> Result<StagedApp, ExtractError> {
    run_in(bytes, &fixture.staging_parent, limits)
}

fn assert_error(result: Result<StagedApp, ExtractError>, code: Code, detail: &str, context: &str) {
    let error = match result {
        Ok(_) => panic!("{context}: extraction must fail"),
        Err(error) => error,
    };
    assert_eq!(error.code(), code, "{context}: {error}");
    assert_eq!(format!("{error}"), format!("{code}: {detail}"), "{context}");
}

fn mode_of(path: &Path) -> u32 {
    fs::symlink_metadata(path).expect("fixture metadata").mode() & 0o777
}

fn assert_mode(path: &Path, expected: u32, context: &str) {
    assert_eq!(mode_of(path), expected, "{context}: {}", path.display());
}

fn assert_file(path: &Path, expected: &[u8], mode: u32, context: &str) {
    assert_eq!(
        fs::read(path).expect("fixture file read"),
        expected,
        "{context}"
    );
    assert_mode(path, mode, context);
}

fn assert_symlink(path: &Path, target: &[u8], context: &str) {
    let metadata = fs::symlink_metadata(path).expect("fixture link metadata");
    assert!(metadata.file_type().is_symlink(), "{context}");
    assert_eq!(
        fs::read_link(path)
            .expect("fixture link target")
            .as_os_str()
            .as_bytes(),
        target,
        "{context}"
    );
}

fn assert_staging_private(staged: &StagedApp, context: &str) {
    let metadata = fs::symlink_metadata(staged.staging_path()).expect("staging metadata");
    assert!(metadata.is_dir(), "{context}");
    assert_eq!(metadata.mode() & 0o777, 0o700, "{context}");
    assert_eq!(metadata.uid(), unsafe { libc::geteuid() }, "{context}");
    let name = staged
        .staging_path()
        .file_name()
        .expect("staging name")
        .as_bytes();
    assert!(
        name.starts_with(b".Sluice-update-"),
        "{context}: {:?}",
        String::from_utf8_lossy(name)
    );
    assert_eq!(
        staged.bundle_path(),
        staged.staging_path().join(OsStr::from_bytes(BUNDLE_ROOT)),
        "{context}"
    );
    assert!(staged.bundle_path().is_dir(), "{context}");
}

// --------------------------------------------------------------------------
// Positive: the exact producer archive through the verified descriptor
// --------------------------------------------------------------------------

#[test]
fn extracts_the_exact_producer_archive_from_a_verified_descriptor() {
    let fixture = new_fixture();
    let archive = verified_fixture();
    assert_eq!(archive.len() as usize, ARCHIVE_LEN);

    let staged_app = extract_verified_app(archive, &fixture.staging_parent)
        .expect("producer archive must extract");

    // Private staging is a fresh 0700 directory inside the requested parent.
    assert_staging_private(&staged_app, "producer archive");
    fixture.assert_only_staging(&staged_app, "producer archive");
    fixture.assert_untouched("producer archive");
    assert_eq!(staged_app.entries(), 22);
    assert_eq!(staged_app.bytes(), 211);

    let bundle = staged_app.bundle_path();
    assert_mode(bundle, 0o755, "bundle root");
    let contents = bundle.join("Contents");
    assert_mode(&contents, 0o755, "Contents");
    assert_file(
        &contents.join("Info.plist"),
        b"<?xml version=\"1.0\"?><plist><dict><key>CFBundleExecutable</key><string>sluice-gui</string></dict></plist>\n",
        0o644,
        "Contents/Info.plist",
    );
    assert_file(
        &contents.join("MacOS/sluice-gui"),
        b"#!/bin/sh\nprintf fixture\n",
        0o755,
        "Contents/MacOS/sluice-gui",
    );
    assert_file(
        &contents.join("Resources/updater-fixture.txt"),
        b"archive extraction fixture payload\n",
        0o644,
        "Contents/Resources/updater-fixture.txt",
    );
    // Producer directories keep their exact modes, including a non-default one
    // and an empty directory that exists only as a member.
    assert_mode(
        &contents.join("Resources/empty-directory"),
        0o750,
        "empty directory",
    );
    assert_eq!(
        fs::read_dir(contents.join("Resources/empty-directory"))
            .expect("empty directory listing")
            .count(),
        0,
        "empty directory"
    );

    // A long path arrives only through its local PAX `path` record.
    let long = contents
        .join("Resources/a-very-long-producer-directory-name-that-cannot-fit-in-a-ustar-field");
    assert_mode(&long, 0o755, "long producer directory");
    assert_file(
        &long.join("nested-member-with-a-long-name-for-a-pax-path-record.txt"),
        b"long member\n",
        0o640,
        "long nested member",
    );

    // Legitimate framework links: exact targets, never dereferenced.
    let framework = contents.join("Frameworks/Test.framework");
    assert_file(
        &framework.join("Versions/A/Test"),
        b"framework binary\n",
        0o755,
        "framework binary",
    );
    assert_file(
        &framework.join("Versions/A/Resources/Info.plist"),
        b"framework plist\n",
        0o644,
        "framework plist",
    );
    assert_symlink(
        &framework.join("Versions/Current"),
        b"A",
        "Versions/Current",
    );
    assert_symlink(
        &framework.join("Test"),
        b"Versions/Current/Test",
        "framework Test",
    );
    assert_symlink(
        &framework.join("Resources"),
        b"Versions/Current/Resources",
        "framework Resources",
    );
    assert_eq!(
        fs::read(framework.join("Test")).expect("read through in-bundle link"),
        b"framework binary\n",
        "an in-bundle link must stay usable"
    );

    // A `..` target and a target longer than the ustar field, both in-bundle.
    assert_symlink(
        &contents.join("Resources/executable-link"),
        b"../MacOS/sluice-gui",
        "executable link",
    );
    assert_symlink(
        &contents.join("Resources/long-link-to-deep-member"),
        b"a-very-long-producer-directory-name-that-cannot-fit-in-a-ustar-field/nested-member-with-a-long-name-for-a-pax-path-record.txt",
        "long link target",
    );
}

#[test]
fn private_staging_is_removed_on_drop_and_kept_by_into_parts() {
    let fixture = new_fixture();

    let staged_app = extract_verified_app(verified_fixture(), &fixture.staging_parent)
        .expect("producer archive must extract");
    let staging_path = staged_app.staging_path().to_path_buf();
    assert_staging_private(&staged_app, "before drop");
    drop(staged_app);
    assert!(
        !staging_path.exists(),
        "dropping the staged app must remove its private staging tree"
    );
    fixture.assert_no_staging_left("after drop");
    fixture.assert_untouched("after drop");

    let staged_app = extract_verified_app(verified_fixture(), &fixture.staging_parent)
        .expect("producer archive must extract");
    let staging_path = staged_app.staging_path().to_path_buf();
    let bundle_path = staged_app.bundle_path().to_path_buf();
    let (kept_staging, kept_bundle) = staged_app.into_parts();
    assert_eq!(kept_staging, staging_path);
    assert_eq!(kept_bundle, bundle_path);
    assert!(
        kept_bundle.join("Contents/Info.plist").is_file(),
        "kept bundle"
    );
    // The caller now owns the tree and is responsible for removing it.
    fs::remove_dir_all(&kept_staging).expect("remove kept staging");
    fixture.assert_no_staging_left("after into_parts cleanup");
    fixture.assert_untouched("after into_parts cleanup");
}

#[test]
fn cleanup_is_bound_to_the_created_inode_after_its_parent_moves() {
    let fixture = new_fixture();
    let staged_app = extract_verified_app(verified_fixture(), &fixture.staging_parent)
        .expect("producer archive must extract");
    let staging_name = staged_app
        .staging_path()
        .file_name()
        .expect("staging name")
        .to_os_string();

    // Move the whole staging parent, then put a decoy with the same staging
    // name at the old ambient path. Cleanup must reach the inode it created
    // through its bound descriptors, never the replacement path.
    let moved = fixture.staging_parent.with_file_name("staging-moved");
    fs::rename(&fixture.staging_parent, &moved).expect("move staging parent");
    fs::create_dir(&fixture.staging_parent).expect("replacement staging parent");
    fs::set_permissions(&fixture.staging_parent, Permissions::from_mode(0o700))
        .expect("private replacement parent");
    let decoy = fixture.staging_parent.join(&staging_name);
    fs::create_dir(&decoy).expect("decoy staging directory");
    fs::write(decoy.join("sentinel"), b"untouched").expect("decoy sentinel");

    drop(staged_app);

    assert!(
        !moved.join(&staging_name).exists(),
        "dropping the staged app must remove the inode it created even after an ancestor move"
    );
    assert_eq!(
        fs::read(decoy.join("sentinel")).expect("decoy sentinel read"),
        b"untouched",
        "cleanup must not follow the stale ambient staging path"
    );
    assert!(decoy.is_dir(), "cleanup must not delete the decoy tree");
    fixture.assert_untouched("moved staging parent cleanup");
}

#[test]
fn drop_leaves_a_reused_staging_name_alone() {
    for reuse in [false, true] {
        let fixture = new_fixture();
        let staged = extract_verified_app(verified_fixture(), &fixture.staging_parent).unwrap();
        let path = staged.staging_path().to_path_buf();
        let moved = path.with_file_name("original-staging");
        fs::rename(&path, moved).unwrap();
        assert!(!path.exists());
        if reuse {
            // An empty replacement exposes an erroneous AT_REMOVEDIR.
            fs::create_dir(&path).unwrap();
        }
        drop(staged);
        assert_eq!(
            path.is_dir(),
            reuse,
            "cleanup must not remove a replacement"
        );
        fixture.assert_untouched("staging name reuse");
    }
}

#[test]
fn exact_tree_digest_accepts_framework_links_but_binds_the_literal_target() {
    let fixture = new_fixture();
    let staged = extract_verified_app(verified_fixture(), &fixture.staging_parent).unwrap();
    staged
        .verify_tree()
        .expect("unmodified package, including links");
    let link = staged
        .bundle_path()
        .join("Contents/Frameworks/Test.framework/Versions/Current");
    let original = fs::canonicalize(&link).unwrap();
    fs::remove_file(&link).unwrap();
    symlink("./A", &link).unwrap();
    assert_eq!(fs::canonicalize(&link).unwrap(), original);
    assert_eq!(
        staged.verify_tree().unwrap_err().code(),
        Code::BundleMismatch
    );
}

#[test]
fn exact_tree_digest_binds_ordinary_resources_and_modes() {
    let fixture = new_fixture();
    let staged = extract_verified_app(verified_fixture(), &fixture.staging_parent).unwrap();
    let resource = staged
        .bundle_path()
        .join("Contents/Resources/updater-fixture.txt");
    let original = fs::read(&resource).unwrap();
    let mut changed = original.clone();
    changed[0] ^= 1;
    fs::write(&resource, changed).unwrap();
    assert_eq!(
        staged.verify_tree().unwrap_err().code(),
        Code::BundleMismatch
    );

    fs::write(&resource, original).unwrap();
    staged
        .verify_tree()
        .expect("timestamps are not part of package identity");
    fs::set_permissions(
        &resource,
        Permissions::from_mode(mode_of(&resource) ^ 0o100),
    )
    .unwrap();
    assert_eq!(
        staged.verify_tree().unwrap_err().code(),
        Code::BundleMismatch
    );
}

#[test]
fn restrictive_producer_directory_modes_are_applied_after_every_member() {
    let fixture = new_fixture();
    let mut tar = Tar::new();
    tar.directory(b"Sluice.app/");
    tar.member(b"Sluice.app/Contents/", b'5', 0o500, b"", b"");
    tar.file(b"Sluice.app/Contents/locked.txt", b"locked\n");
    tar.member(b"Sluice.app/Contents/nested/", b'5', 0o500, b"", b"");
    tar.file(b"Sluice.app/Contents/nested/deep.txt", b"deep\n");
    let bytes = tar.finish();

    let staged_app = run(&bytes, &fixture, &ExtractionLimits::default())
        .expect("restrictive modes must not block their own children");
    assert_mode(
        &staged_app.bundle_path().join("Contents"),
        0o500,
        "locked directory",
    );
    assert_mode(
        &staged_app.bundle_path().join("Contents/nested"),
        0o500,
        "locked nested directory",
    );
    assert_file(
        &staged_app.bundle_path().join("Contents/nested/deep.txt"),
        b"deep\n",
        0o644,
        "child below a locked directory",
    );
    drop(staged_app);
    fixture.assert_no_staging_left("restrictive modes after drop");
    fixture.assert_untouched("restrictive modes");
}

#[test]
fn a_changed_descriptor_length_after_verification_is_refused() {
    let fixture = new_fixture();
    let archive = verified_fixture();
    let length = archive.len();
    // Extend the already-verified descriptor without moving its offset; the
    // extractor must notice the authenticated length no longer matches.
    let result =
        unsafe { libc::ftruncate(archive.file().as_raw_fd(), (length + 1) as libc::off_t) };
    assert_eq!(result, 0, "extend the verified descriptor");
    assert_error(
        extract_verified_app(archive, &fixture.staging_parent),
        Code::BundleMismatch,
        "verified archive length changed after verification",
        "changed descriptor",
    );
    fixture.assert_no_staging_left("changed descriptor");
    fixture.assert_untouched("changed descriptor");
}

// --------------------------------------------------------------------------
// Input-level refusals
// --------------------------------------------------------------------------

#[test]
fn refuses_empty_oversized_and_mispositioned_input() {
    let fixture = new_fixture();

    assert_error(
        extract_archive_for_test(
            staged(b""),
            0,
            &fixture.staging_parent,
            &ExtractionLimits::default(),
        ),
        Code::BundleMismatch,
        "verified archive is empty",
        "empty archive",
    );

    let bytes = minimal_archive();
    let limits = ExtractionLimits {
        max_archive_bytes: 8,
        ..ExtractionLimits::default()
    };
    assert_error(
        run(&bytes, &fixture, &limits),
        Code::TooLarge,
        "verified archive exceeds its extraction bound",
        "oversized archive",
    );

    let mut file = staged(&bytes);
    file.seek(SeekFrom::Start(1)).expect("move descriptor");
    assert_error(
        extract_archive_for_test(
            file,
            bytes.len() as u64,
            &fixture.staging_parent,
            &ExtractionLimits::default(),
        ),
        Code::Io,
        "verified archive is not positioned at its start",
        "mispositioned descriptor",
    );

    assert_error(
        extract_archive_for_test(
            staged(&bytes),
            bytes.len() as u64 + 1,
            &fixture.staging_parent,
            &ExtractionLimits::default(),
        ),
        Code::BundleMismatch,
        "verified archive length changed after verification",
        "declared length mismatch",
    );
    fixture.assert_no_staging_left("refused input");
    fixture.assert_untouched("refused input");
}

#[test]
fn refuses_a_staging_parent_that_is_not_private() {
    let fixture = new_fixture();
    let bytes = minimal_archive();

    // A relative parent is not the absolute install-volume directory.
    assert_error(
        extract_archive_for_test(
            staged(&bytes),
            bytes.len() as u64,
            Path::new("relative-staging"),
            &ExtractionLimits::default(),
        ),
        Code::InvalidRequest,
        "staging parent is not a private absolute directory",
        "relative parent",
    );

    // `.` exists and would be owner-controlled, but it is not the absolute
    // install-volume directory the caller must supply.
    assert_error(
        extract_archive_for_test(
            staged(&bytes),
            bytes.len() as u64,
            Path::new("."),
            &ExtractionLimits::default(),
        ),
        Code::InvalidRequest,
        "staging parent is not a private absolute directory",
        "existing relative parent",
    );

    // A missing parent is refused rather than created.
    assert_error(
        extract_archive_for_test(
            staged(&bytes),
            bytes.len() as u64,
            &fixture.staging_parent.join("missing"),
            &ExtractionLimits::default(),
        ),
        Code::InvalidRequest,
        "staging parent is not a private absolute directory",
        "missing parent",
    );

    // A regular file is not a directory.
    let file_parent = fixture.staging_parent.join("plain-file");
    fs::write(&file_parent, b"not a directory").expect("plain file parent");
    assert_error(
        extract_archive_for_test(
            staged(&bytes),
            bytes.len() as u64,
            &file_parent,
            &ExtractionLimits::default(),
        ),
        Code::InvalidRequest,
        "staging parent is not a private absolute directory",
        "file parent",
    );

    // Another principal could rename or replace a group-writable parent.
    let shared = fixture.staging_parent.join("shared");
    fs::create_dir(&shared).expect("shared parent");
    fs::set_permissions(&shared, Permissions::from_mode(0o770)).expect("shared mode");
    assert_error(
        extract_archive_for_test(
            staged(&bytes),
            bytes.len() as u64,
            &shared,
            &ExtractionLimits::default(),
        ),
        Code::InvalidRequest,
        "staging parent is not a private absolute directory",
        "group-writable parent",
    );
    fs::set_permissions(&shared, Permissions::from_mode(0o700)).expect("restore shared mode");

    // A world-writable parent is the classic shared-temporary-directory case.
    let world = fixture.staging_parent.join("world");
    fs::create_dir(&world).expect("world parent");
    fs::set_permissions(&world, Permissions::from_mode(0o777)).expect("world mode");
    assert_error(
        extract_archive_for_test(
            staged(&bytes),
            bytes.len() as u64,
            &world,
            &ExtractionLimits::default(),
        ),
        Code::InvalidRequest,
        "staging parent is not a private absolute directory",
        "world-writable parent",
    );
    fs::set_permissions(&world, Permissions::from_mode(0o700)).expect("restore world mode");

    // Staging is private only when no other principal can read or search it.
    let readable = fixture.staging_parent.join("group-readable");
    fs::create_dir(&readable).expect("readable parent");
    fs::set_permissions(&readable, Permissions::from_mode(0o750)).expect("readable mode");
    assert_error(
        extract_archive_for_test(
            staged(&bytes),
            bytes.len() as u64,
            &readable,
            &ExtractionLimits::default(),
        ),
        Code::InvalidRequest,
        "staging parent is not a private absolute directory",
        "group-readable parent",
    );
    fs::set_permissions(&readable, Permissions::from_mode(0o700)).expect("restore readable mode");

    // A writable ancestor can replace the final parent behind the caller's
    // back, so the whole chain must be trusted, not only the last component.
    let unsafe_base = fixture.staging_parent.join("unsafe-base");
    fs::create_dir(&unsafe_base).expect("unsafe ancestor");
    fs::set_permissions(&unsafe_base, Permissions::from_mode(0o770)).expect("unsafe ancestor mode");
    let nested = unsafe_base.join("private");
    fs::create_dir(&nested).expect("private leaf");
    fs::set_permissions(&nested, Permissions::from_mode(0o700)).expect("private leaf mode");
    assert_error(
        extract_archive_for_test(
            staged(&bytes),
            bytes.len() as u64,
            &nested,
            &ExtractionLimits::default(),
        ),
        Code::InvalidRequest,
        "staging parent is not a private absolute directory",
        "group-writable ancestor",
    );
    fs::set_permissions(&unsafe_base, Permissions::from_mode(0o700))
        .expect("restore ancestor mode");

    // A symlinked parent spells a different directory than the one the caller
    // must supply; no-follow component binding refuses it.
    let private = fixture.staging_parent.join("private");
    fs::create_dir(&private).expect("private parent");
    fs::set_permissions(&private, Permissions::from_mode(0o700)).expect("private mode");
    let linked = fixture.staging_parent.join("linked");
    symlink(&private, &linked).expect("symlinked parent");
    assert_error(
        extract_archive_for_test(
            staged(&bytes),
            bytes.len() as u64,
            &linked,
            &ExtractionLimits::default(),
        ),
        Code::InvalidRequest,
        "staging parent is not a private absolute directory",
        "symlinked parent",
    );

    fixture.assert_untouched("unsafe staging parent");
}

#[test]
fn refuses_a_staging_parent_with_an_acl_write_grant() {
    let fixture = new_fixture();
    // Mode 0700 alone looks private; the extended ACL is the only evidence
    // that another principal may add entries to the parent.
    add_acl(&fixture.staging_parent, "everyone allow add_file");
    assert_eq!(
        fs::metadata(&fixture.staging_parent)
            .expect("parent metadata")
            .mode()
            & 0o777,
        0o700,
        "the ACL must not change the mode bits"
    );
    let bytes = minimal_archive();
    let result = run(&bytes, &fixture, &ExtractionLimits::default());
    clear_acl(&fixture.staging_parent);

    assert_error(
        result,
        Code::InvalidRequest,
        "staging parent is not a private absolute directory",
        "ACL write grant on parent",
    );
    fixture.assert_no_staging_left("ACL write grant on parent");
    fixture.assert_untouched("ACL write grant on parent");
}

#[test]
fn refuses_a_staging_directory_that_inherits_an_acl() {
    let fixture = new_fixture();
    // A read-only inheritable entry leaves the parent itself non-writable, so
    // only the fresh staging directory can reveal the inherited ACL.
    add_acl(
        &fixture.staging_parent,
        "everyone allow read,file_inherit,directory_inherit",
    );
    assert_eq!(
        fs::metadata(&fixture.staging_parent)
            .expect("parent metadata")
            .mode()
            & 0o777,
        0o700,
        "the ACL must not change the mode bits"
    );
    let bytes = minimal_archive();
    let result = run(&bytes, &fixture, &ExtractionLimits::default());
    clear_acl(&fixture.staging_parent);

    assert_error(
        result,
        Code::Io,
        "private staging directory is not owner-controlled",
        "inherited staging ACL",
    );
    fixture.assert_no_staging_left("inherited staging ACL");
    fixture.assert_untouched("inherited staging ACL");
}

// --------------------------------------------------------------------------
// Member path rules
// --------------------------------------------------------------------------

#[test]
fn refuses_member_paths_that_are_not_a_bundle_relative_path() {
    let cases: &[(&str, Vec<u8>)] = &[
        ("parent component", {
            let mut t = Tar::new();
            t.file(b"Sluice.app/../escape.txt", b"x");
            t.finish()
        }),
        ("current component", {
            let mut t = Tar::new();
            t.file(b"Sluice.app/./member.txt", b"x");
            t.finish()
        }),
        ("empty component", {
            let mut t = Tar::new();
            t.file(b"Sluice.app//member.txt", b"x");
            t.finish()
        }),
        ("absolute path", {
            let mut t = Tar::new();
            t.file(b"/Sluice.app/member.txt", b"x");
            t.finish()
        }),
        ("trailing separator on a file", {
            let mut t = Tar::new();
            t.file(b"Sluice.app/member.txt/", b"x");
            t.finish()
        }),
        ("double trailing separator", {
            let mut t = Tar::new();
            t.member(b"Sluice.app//", b'5', 0o755, b"", b"");
            t.finish()
        }),
        ("empty name", {
            let mut t = Tar::new();
            t.file(b"", b"x");
            t.finish()
        }),
    ];

    for (context, bytes) in cases {
        let fixture = new_fixture();
        assert_error(
            run(bytes, &fixture, &ExtractionLimits::default()),
            Code::BundleMismatch,
            "archive member path is not a safe bundle-relative path",
            context,
        );
        fixture.assert_no_staging_left(context);
        fixture.assert_untouched(context);
    }
}

#[test]
fn refuses_members_outside_the_single_bundle_root() {
    let fixture = new_fixture();

    let mut tar = Tar::new();
    tar.directory(b"Sluice.app/");
    tar.directory(b"Other.app/");
    assert_error(
        run(&tar.finish(), &fixture, &ExtractionLimits::default()),
        Code::BundleMismatch,
        "archive member is outside the app bundle",
        "second root",
    );

    let mut tar = Tar::new();
    tar.file(b"Other.app/member.txt", b"x");
    assert_error(
        run(&tar.finish(), &fixture, &ExtractionLimits::default()),
        Code::BundleMismatch,
        "archive member is outside the app bundle",
        "unrelated root",
    );

    // The root must be the first member: the producer writes it first.
    let mut tar = Tar::new();
    tar.directory(b"Sluice.app/Contents/");
    tar.directory(b"Sluice.app/");
    assert_error(
        run(&tar.finish(), &fixture, &ExtractionLimits::default()),
        Code::BundleMismatch,
        "archive member has no preceding real parent directory",
        "root after a member",
    );

    // The root must be a directory, not a file.
    let mut tar = Tar::new();
    tar.file(b"Sluice.app", b"not a bundle");
    assert_error(
        run(&tar.finish(), &fixture, &ExtractionLimits::default()),
        Code::BundleMismatch,
        "archive root is not a directory",
        "root as file",
    );

    // A lone repeated root is a duplicate.
    let mut tar = Tar::new();
    tar.directory(b"Sluice.app/");
    tar.directory(b"Sluice.app/");
    assert_error(
        run(&tar.finish(), &fixture, &ExtractionLimits::default()),
        Code::BundleMismatch,
        "archive repeats or aliases a member",
        "duplicate root",
    );

    // No root at all.
    let mut tar = Tar::new();
    tar.file(b"Sluice.app/member.txt", b"x");
    assert_error(
        run(&tar.finish(), &fixture, &ExtractionLimits::default()),
        Code::BundleMismatch,
        "archive member has no preceding real parent directory",
        "missing root",
    );

    // An archive with no members at all never reaches the root requirement
    // through a member, so the finish check reports it.
    assert_error(
        run(&Tar::new().finish(), &fixture, &ExtractionLimits::default()),
        Code::BundleMismatch,
        "archive does not contain the app bundle root",
        "empty tar",
    );

    fixture.assert_no_staging_left("outside root");
    fixture.assert_untouched("outside root");
}

#[test]
fn refuses_duplicate_and_case_aliased_members() {
    let fixture = new_fixture();

    let mut tar = Tar::new();
    tar.directory(b"Sluice.app/");
    tar.file(b"Sluice.app/member.txt", b"one");
    tar.file(b"Sluice.app/member.txt", b"two");
    assert_error(
        run(&tar.finish(), &fixture, &ExtractionLimits::default()),
        Code::BundleMismatch,
        "archive repeats or aliases a member",
        "duplicate member",
    );

    let mut tar = Tar::new();
    tar.directory(b"Sluice.app/");
    tar.directory(b"Sluice.app/Contents/");
    tar.file(b"Sluice.app/Contents/info.plist", b"lower");
    tar.file(b"Sluice.app/Contents/Info.plist", b"upper");
    assert_error(
        run(&tar.finish(), &fixture, &ExtractionLimits::default()),
        Code::BundleMismatch,
        "archive repeats or aliases a member",
        "case alias",
    );

    // A directory and a file cannot share a path either.
    let mut tar = Tar::new();
    tar.directory(b"Sluice.app/");
    tar.file(b"Sluice.app/member", b"file");
    tar.directory(b"Sluice.app/member/");
    assert_error(
        run(&tar.finish(), &fixture, &ExtractionLimits::default()),
        Code::BundleMismatch,
        "archive repeats or aliases a member",
        "file then directory",
    );

    fixture.assert_no_staging_left("duplicates");
    fixture.assert_untouched("duplicates");
}

#[test]
fn refuses_members_without_a_preceding_real_parent() {
    let fixture = new_fixture();

    let mut tar = Tar::new();
    tar.directory(b"Sluice.app/");
    tar.file(b"Sluice.app/Contents/member.txt", b"x");
    assert_error(
        run(&tar.finish(), &fixture, &ExtractionLimits::default()),
        Code::BundleMismatch,
        "archive member has no preceding real parent directory",
        "missing parent directory",
    );

    let mut tar = Tar::new();
    tar.directory(b"Sluice.app/");
    tar.file(b"Sluice.app/Contents", b"not a directory");
    tar.file(b"Sluice.app/Contents/member.txt", b"x");
    assert_error(
        run(&tar.finish(), &fixture, &ExtractionLimits::default()),
        Code::BundleMismatch,
        "archive member has no preceding real parent directory",
        "file as parent",
    );

    // A symlink is never a valid parent, even when it stays in the bundle.
    let mut tar = Tar::new();
    tar.directory(b"Sluice.app/");
    tar.directory(b"Sluice.app/Contents/");
    tar.symlink(b"Sluice.app/Contents/alias", b".");
    tar.file(b"Sluice.app/Contents/alias/member.txt", b"x");
    assert_error(
        run(&tar.finish(), &fixture, &ExtractionLimits::default()),
        Code::BundleMismatch,
        "archive member has no preceding real parent directory",
        "symlink as parent",
    );

    fixture.assert_no_staging_left("missing parent");
    fixture.assert_untouched("missing parent");
}

// --------------------------------------------------------------------------
// Symlink targets
// --------------------------------------------------------------------------

#[test]
fn refuses_symlink_targets_that_leave_the_bundle() {
    let cases: &[(&str, &str, Vec<u8>)] = &[
        ("parent of the bundle root", "escape", {
            let mut t = Tar::new();
            t.directory(b"Sluice.app/");
            t.symlink(b"Sluice.app/escape", b"..");
            t.finish()
        }),
        ("parent chain out", "escape", {
            let mut t = Tar::new();
            t.directory(b"Sluice.app/");
            t.directory(b"Sluice.app/Contents/");
            t.symlink(b"Sluice.app/Contents/escape", b"../../outside");
            t.finish()
        }),
        ("dot-dot through a member", "escape", {
            let mut t = Tar::new();
            t.directory(b"Sluice.app/");
            t.directory(b"Sluice.app/Contents/");
            t.symlink(b"Sluice.app/Contents/escape", b"../Contents/../../outside");
            t.finish()
        }),
        ("absolute target", "absolute", {
            let mut t = Tar::new();
            t.directory(b"Sluice.app/");
            t.symlink(b"Sluice.app/escape", b"/etc/passwd");
            t.finish()
        }),
        ("empty target", "empty", {
            let mut t = Tar::new();
            t.directory(b"Sluice.app/");
            t.symlink(b"Sluice.app/escape", b"");
            t.finish()
        }),
        ("empty component", "double separator", {
            let mut t = Tar::new();
            t.directory(b"Sluice.app/");
            t.directory(b"Sluice.app/Contents/");
            t.symlink(b"Sluice.app/Contents/escape", b"Contents//member");
            t.finish()
        }),
        ("nul in target", "nul", {
            let mut t = Tar::new();
            t.directory(b"Sluice.app/");
            t.pax(&[&pax_record(b"linkpath", b"member\0hidden")]);
            t.symlink(b"Sluice.app/escape", b"member");
            t.finish()
        }),
    ];

    for (context, detail, bytes) in cases {
        let fixture = new_fixture();
        let (code, text) = if *detail == "absolute"
            || *detail == "empty"
            || *detail == "double separator"
            || *detail == "nul"
        {
            (
                Code::BundleMismatch,
                "archive link target is not a safe relative path",
            )
        } else {
            (
                Code::BundleMismatch,
                "archive link target is outside the app bundle",
            )
        };
        assert_error(
            run(bytes, &fixture, &ExtractionLimits::default()),
            code,
            text,
            context,
        );
        fixture.assert_no_staging_left(context);
        fixture.assert_untouched(context);
    }

    // A link names an in-bundle link to its own directory, so a naive
    // component count sees one `..` while the resolved path needs two.
    let fixture = new_fixture();
    let mut tar = Tar::new();
    tar.directory(b"Sluice.app/");
    tar.directory(b"Sluice.app/Contents/");
    tar.symlink(b"Sluice.app/Contents/inner", b".");
    tar.symlink(b"Sluice.app/Contents/outer", b"inner/../../outside");
    assert_error(
        run(&tar.finish(), &fixture, &ExtractionLimits::default()),
        Code::BundleMismatch,
        "archive link target is outside the app bundle",
        "link chain out",
    );
    fixture.assert_no_staging_left("link chain out");
    fixture.assert_untouched("link chain out");

    // A link to a link that is itself safe still resolves inside the bundle.
    let fixture = new_fixture();
    let mut tar = Tar::new();
    tar.directory(b"Sluice.app/");
    tar.directory(b"Sluice.app/Contents/");
    tar.directory(b"Sluice.app/Contents/leaf/");
    tar.symlink(b"Sluice.app/Contents/inner", b"leaf");
    tar.symlink(b"Sluice.app/Contents/outer", b"inner");
    let staged_app = run(&tar.finish(), &fixture, &ExtractionLimits::default())
        .expect("in-bundle link chains must be accepted");
    assert_symlink(
        &staged_app.bundle_path().join("Contents/outer"),
        b"inner",
        "chained in-bundle link",
    );
    fixture.assert_untouched("link chain in");
}

#[test]
fn refuses_forward_links_that_escape_through_a_later_symlink() {
    // A link created before its target is accepted against the links known at
    // that point. If a later member turns one of those components into a
    // symlink, the kernel resolves `..` from a different depth than the
    // literal path. The complete-tree recheck must refuse both spellings,
    // including the case-alias form a case-insensitive volume accepts.
    for target in [
        b"alias/../../outside".as_slice(),
        b"ALIAS/../../outside".as_slice(),
    ] {
        let fixture = new_fixture();
        let mut tar = Tar::new();
        tar.directory(b"Sluice.app/");
        tar.directory(b"Sluice.app/Contents/");
        tar.symlink(b"Sluice.app/Contents/forward", target);
        tar.symlink(b"Sluice.app/Contents/alias", b".");
        assert_error(
            run(&tar.finish(), &fixture, &ExtractionLimits::default()),
            Code::BundleMismatch,
            "archive link target is outside the app bundle",
            "forward link escape",
        );
        fixture.assert_no_staging_left("forward link escape");
        fixture.assert_untouched("forward link escape");
    }
}

#[test]
fn accepts_forward_link_chains_that_stay_in_the_complete_tree() {
    let fixture = new_fixture();
    let mut tar = Tar::new();
    tar.directory(b"Sluice.app/");
    tar.directory(b"Sluice.app/Contents/");
    // Both links are created before their eventual targets. The complete-tree
    // recheck resolves the whole chain and keeps it usable.
    tar.symlink(b"Sluice.app/Contents/outer", b"inner");
    tar.symlink(b"Sluice.app/Contents/inner", b"leaf");
    tar.directory(b"Sluice.app/Contents/leaf/");
    let staged_app = run(&tar.finish(), &fixture, &ExtractionLimits::default())
        .expect("in-bundle forward link chains must be accepted");

    let contents = staged_app.bundle_path().join("Contents");
    assert_symlink(&contents.join("outer"), b"inner", "forward outer link");
    assert_symlink(&contents.join("inner"), b"leaf", "forward inner link");
    assert!(
        contents.join("outer").is_dir(),
        "a forward chain must resolve to the later directory"
    );
    fixture.assert_untouched("forward link chain");
}

#[test]
fn accepts_in_bundle_symlink_targets_including_forward_references() {
    let fixture = new_fixture();
    let mut tar = Tar::new();
    tar.directory(b"Sluice.app/");
    tar.directory(b"Sluice.app/Contents/");
    tar.directory(b"Sluice.app/Contents/Resources/");
    // A dependency link created before its target, and `..`/`.` targets that
    // stay inside the bundle.
    tar.symlink(b"Sluice.app/Contents/Resources/forward", b"../target");
    tar.symlink(b"Sluice.app/Contents/Resources/dot", b".");
    tar.symlink(b"Sluice.app/Contents/Resources/parent", b"..");
    tar.file(b"Sluice.app/Contents/target", b"target\n");
    let staged_app = run(&tar.finish(), &fixture, &ExtractionLimits::default())
        .expect("in-bundle symlinks must be accepted");

    let resources = staged_app.bundle_path().join("Contents/Resources");
    assert_symlink(&resources.join("forward"), b"../target", "forward link");
    assert_symlink(&resources.join("dot"), b".", "dot link");
    assert_symlink(&resources.join("parent"), b"..", "parent link");
    assert_eq!(
        fs::read(resources.join("forward")).expect("read forward link"),
        b"target\n",
        "a forward link must resolve after extraction"
    );
    fixture.assert_untouched("in-bundle symlinks");
}

// --------------------------------------------------------------------------
// Member types and modes
// --------------------------------------------------------------------------

#[test]
fn refuses_unsupported_member_types() {
    let cases: &[(&str, u8, &[u8])] = &[
        ("hard link", b'1', b"Sluice.app/target"),
        ("character device", b'3', b""),
        ("block device", b'4', b""),
        ("fifo", b'6', b""),
        ("contiguous file", b'7', b""),
        ("gnu sparse", b'S', b""),
        ("gnu long name", b'L', b""),
        ("gnu long link", b'K', b""),
        ("global pax header", b'g', b""),
        ("unknown type", b'Z', b""),
    ];

    for (context, kind, link) in cases {
        let fixture = new_fixture();
        let mut tar = Tar::new();
        tar.directory(b"Sluice.app/");
        tar.member(b"Sluice.app/odd", *kind, 0o755, link, b"");
        assert_error(
            run(&tar.finish(), &fixture, &ExtractionLimits::default()),
            Code::BundleMismatch,
            "archive member type is not supported",
            context,
        );
        fixture.assert_no_staging_left(context);
        fixture.assert_untouched(context);
    }
}

#[test]
fn refuses_modes_outside_plain_permissions() {
    for (context, mode) in [
        ("setuid file", 0o4755),
        ("setgid file", 0o2755),
        ("sticky directory", 0o1755),
    ] {
        let fixture = new_fixture();
        let mut tar = Tar::new();
        tar.directory(b"Sluice.app/");
        if mode & 0o1700 == 0o1000 {
            tar.member(b"Sluice.app/odd/", b'5', mode, b"", b"");
        } else {
            tar.member(b"Sluice.app/odd", b'0', mode, b"", b"x");
        }
        assert_error(
            run(&tar.finish(), &fixture, &ExtractionLimits::default()),
            Code::BundleMismatch,
            "archive member mode is not a plain permission",
            context,
        );
        fixture.assert_no_staging_left(context);
        fixture.assert_untouched(context);
    }
}

// --------------------------------------------------------------------------
// PAX extension records
// --------------------------------------------------------------------------

#[test]
fn refuses_pax_records_that_are_unknown_ambiguous_or_ill_formed() {
    // A `size` record would make the stream layout depend on the extension.
    let fixture = new_fixture();
    let mut tar = Tar::new();
    tar.directory(b"Sluice.app/");
    tar.pax(&[&pax_record(b"size", b"4")]);
    tar.file(b"Sluice.app/member", b"data");
    assert_error(
        run(&tar.finish(), &fixture, &ExtractionLimits::default()),
        Code::BundleMismatch,
        "archive extension records are malformed or unsupported",
        "pax size",
    );
    fixture.assert_no_staging_left("pax size");

    // Unknown keys cannot be silently ignored.
    let fixture = new_fixture();
    let mut tar = Tar::new();
    tar.directory(b"Sluice.app/");
    tar.pax(&[&pax_record(b"unknown.key", b"value")]);
    tar.file(b"Sluice.app/member", b"data");
    assert_error(
        run(&tar.finish(), &fixture, &ExtractionLimits::default()),
        Code::BundleMismatch,
        "archive extension records are malformed or unsupported",
        "pax unknown key",
    );
    fixture.assert_no_staging_left("pax unknown key");

    // Duplicate `path` records are ambiguous.
    let fixture = new_fixture();
    let mut tar = Tar::new();
    tar.directory(b"Sluice.app/");
    tar.pax(&[
        &pax_record(b"path", b"Sluice.app/one"),
        &pax_record(b"path", b"Sluice.app/two"),
    ]);
    tar.file(b"Sluice.app/member", b"data");
    assert_error(
        run(&tar.finish(), &fixture, &ExtractionLimits::default()),
        Code::BundleMismatch,
        "archive extension records are malformed or unsupported",
        "pax duplicate path",
    );
    fixture.assert_no_staging_left("pax duplicate path");

    // A record length that runs past the payload.
    let fixture = new_fixture();
    let mut tar = Tar::new();
    tar.directory(b"Sluice.app/");
    tar.pax(&[b"99 path=short\n"]);
    tar.file(b"Sluice.app/member", b"data");
    assert_error(
        run(&tar.finish(), &fixture, &ExtractionLimits::default()),
        Code::BundleMismatch,
        "archive extension records are malformed or unsupported",
        "pax overlong length",
    );
    fixture.assert_no_staging_left("pax overlong length");

    // A record without its terminating newline.
    let fixture = new_fixture();
    let mut tar = Tar::new();
    tar.directory(b"Sluice.app/");
    tar.pax(&[b"16 path=member.txt"]);
    tar.file(b"Sluice.app/member", b"data");
    assert_error(
        run(&tar.finish(), &fixture, &ExtractionLimits::default()),
        Code::BundleMismatch,
        "archive extension records are malformed or unsupported",
        "pax missing newline",
    );
    fixture.assert_no_staging_left("pax missing newline");

    // Two extension headers for one member.
    let fixture = new_fixture();
    let mut tar = Tar::new();
    tar.directory(b"Sluice.app/");
    tar.pax(&[&pax_record(b"mtime", b"1")]);
    tar.pax(&[&pax_record(b"mtime", b"2")]);
    tar.file(b"Sluice.app/member", b"data");
    assert_error(
        run(&tar.finish(), &fixture, &ExtractionLimits::default()),
        Code::BundleMismatch,
        "archive extension records are malformed or unsupported",
        "two pax headers",
    );
    fixture.assert_no_staging_left("two pax headers");

    // An extension header with no member after it.
    let fixture = new_fixture();
    let mut tar = Tar::new();
    tar.directory(b"Sluice.app/");
    tar.pax(&[&pax_record(b"mtime", b"1")]);
    assert_error(
        run(&tar.finish(), &fixture, &ExtractionLimits::default()),
        Code::BundleMismatch,
        "archive extension records are malformed or unsupported",
        "trailing pax header",
    );
    fixture.assert_no_staging_left("trailing pax header");

    // A `path` record is authoritative and still has to be safe.
    let fixture = new_fixture();
    let mut tar = Tar::new();
    tar.directory(b"Sluice.app/");
    tar.pax(&[&pax_record(b"path", b"Sluice.app/../escape")]);
    tar.file(b"Sluice.app/member", b"data");
    assert_error(
        run(&tar.finish(), &fixture, &ExtractionLimits::default()),
        Code::BundleMismatch,
        "archive member path is not a safe bundle-relative path",
        "pax path traversal",
    );
    fixture.assert_no_staging_left("pax path traversal");

    // A link target on a regular file is an ambiguity another parser would
    // resolve as a hard link.
    let fixture = new_fixture();
    let mut tar = Tar::new();
    tar.directory(b"Sluice.app/");
    tar.pax(&[&pax_record(b"linkpath", b"Sluice.app/other")]);
    tar.file(b"Sluice.app/member", b"data");
    assert_error(
        run(&tar.finish(), &fixture, &ExtractionLimits::default()),
        Code::BundleMismatch,
        "archive extension records are malformed or unsupported",
        "pax linkpath on a file",
    );
    fixture.assert_no_staging_left("pax linkpath on a file");
}

#[test]
fn accepts_metadata_only_pax_records_that_the_producer_emits() {
    let fixture = new_fixture();
    let mut tar = Tar::new();
    tar.directory(b"Sluice.app/");
    let target =
        b"Sluice.app/a-very-long-member-name-that-needs-a-local-pax-path-record-and-still-fits";
    tar.pax(&[
        &pax_record(b"path", target),
        &pax_record(b"mtime", b"1795446291.025765"),
        &pax_record(b"uname", b"builder"),
        &pax_record(b"gname", b"staff"),
    ]);
    tar.file(b"Sluice.app/truncated-header-name", b"pax\n");
    let staged_app = run(&tar.finish(), &fixture, &ExtractionLimits::default())
        .expect("metadata-only PAX records must be accepted");
    assert_file(
        &staged_app
            .bundle_path()
            .join("a-very-long-member-name-that-needs-a-local-pax-path-record-and-still-fits"),
        b"pax\n",
        0o644,
        "pax path member",
    );
    fixture.assert_untouched("metadata-only pax");
}

// --------------------------------------------------------------------------
// Tail, padding and bounds
// --------------------------------------------------------------------------

#[test]
fn refuses_data_after_the_final_member() {
    // Non-zero bytes after the zero terminator.
    let fixture = new_fixture();
    let mut tar = Tar::new();
    tar.directory(b"Sluice.app/");
    let bytes = tar.finish_with_tail(b"garbage");
    assert_error(
        run(&bytes, &fixture, &ExtractionLimits::default()),
        Code::BundleMismatch,
        "archive has data after its final member",
        "non-zero tail",
    );
    fixture.assert_no_staging_left("non-zero tail");

    // Too much zero padding is a size failure.
    let fixture = new_fixture();
    let mut tar = Tar::new();
    tar.directory(b"Sluice.app/");
    let bytes = tar.finish_with_tail(&vec![0_u8; 128 * 1024]);
    assert_error(
        run(&bytes, &fixture, &ExtractionLimits::default()),
        Code::TooLarge,
        "archive exceeds extraction bounds",
        "excess padding",
    );
    fixture.assert_no_staging_left("excess padding");

    // Bytes after the gzip stream are not part of the archive.
    let fixture = new_fixture();
    let mut bytes = minimal_archive();
    bytes.extend_from_slice(b"trailing gzip bytes");
    // A concatenated non-gzip tail fails while the decoder looks for a second
    // member; the fixed format error is the fail-closed result.
    assert_error(
        run(&bytes, &fixture, &ExtractionLimits::default()),
        Code::BundleMismatch,
        "archive is not a gzip tar bundle",
        "gzip tail",
    );
    fixture.assert_no_staging_left("gzip tail");

    // A member whose declared data is cut off by the end of the stream.
    let fixture = new_fixture();
    let mut tar = Tar::new();
    tar.directory(b"Sluice.app/");
    let mut bytes = tar.bytes.clone();
    bytes.extend_from_slice(&header(b"Sluice.app/truncated", b'0', 0o644, b"", 4096));
    bytes.extend_from_slice(b"only a few bytes");
    let bytes = gzip(&bytes);
    assert_error(
        run(&bytes, &fixture, &ExtractionLimits::default()),
        Code::BundleMismatch,
        "archive ended inside a member",
        "truncated member",
    );
    fixture.assert_no_staging_left("truncated member");

    // A gzip stream cut off part-way through its payload.
    let fixture = new_fixture();
    let mut bytes = minimal_archive();
    bytes.truncate(bytes.len() - 8);
    assert_error(
        run(&bytes, &fixture, &ExtractionLimits::default()),
        Code::BundleMismatch,
        "archive is not a gzip tar bundle",
        "truncated gzip",
    );
    fixture.assert_no_staging_left("truncated gzip");

    fixture.assert_untouched("tail cases");
}

#[test]
fn enforces_decompressed_bounds_against_a_gzip_bomb() {
    let fixture = new_fixture();
    // Compresses to almost nothing but expands far past the injected ceiling.
    let mut tar = Tar::new();
    tar.directory(b"Sluice.app/");
    let bytes = tar.finish_with_tail(&vec![0_u8; 4 * 1024 * 1024]);

    let limits = ExtractionLimits {
        max_bundle_bytes: 1024 * 1024,
        max_padding_bytes: 8 * 1024 * 1024,
        ..ExtractionLimits::default()
    };
    assert_error(
        run(&bytes, &fixture, &limits),
        Code::TooLarge,
        "archive exceeds extraction bounds",
        "gzip bomb",
    );
    fixture.assert_no_staging_left("gzip bomb");
    fixture.assert_untouched("gzip bomb");
}

#[test]
fn enforces_member_count_size_path_link_and_pax_bounds() {
    // A declared file size over the per-file bound is refused before writing.
    let fixture = new_fixture();
    let mut tar = Tar::new();
    tar.directory(b"Sluice.app/");
    tar.member(b"Sluice.app/big", b'0', 0o644, b"", &[]);
    let mut bytes = tar.bytes.clone();
    // Patch the declared size to a value larger than the injected bound.
    let patched = header(b"Sluice.app/big", b'0', 0o644, b"", 4096);
    let len = bytes.len();
    bytes[len - 512..].copy_from_slice(&patched);
    let bytes = gzip(&bytes);
    let limits = ExtractionLimits {
        max_file_bytes: 16,
        ..ExtractionLimits::default()
    };
    assert_error(
        run(&bytes, &fixture, &limits),
        Code::TooLarge,
        "archive file exceeds extraction bounds",
        "declared file size",
    );
    fixture.assert_no_staging_left("declared file size");

    // Too many records.
    let fixture = new_fixture();
    let mut tar = Tar::new();
    tar.directory(b"Sluice.app/");
    for index in 0..4 {
        tar.file(format!("Sluice.app/member-{index}").as_bytes(), b"x");
    }
    let limits = ExtractionLimits {
        max_entries: 3,
        ..ExtractionLimits::default()
    };
    assert_error(
        run(&tar.finish(), &fixture, &limits),
        Code::TooLarge,
        "archive exceeds extraction bounds",
        "entry count",
    );
    fixture.assert_no_staging_left("entry count");

    // A path over the injected bound.
    let fixture = new_fixture();
    let mut tar = Tar::new();
    tar.directory(b"Sluice.app/");
    tar.file(b"Sluice.app/0123456789", b"x");
    let limits = ExtractionLimits {
        max_path_bytes: 20,
        ..ExtractionLimits::default()
    };
    assert_error(
        run(&tar.finish(), &fixture, &limits),
        Code::BundleMismatch,
        "archive member path is not a safe bundle-relative path",
        "path bound",
    );
    fixture.assert_no_staging_left("path bound");

    // A single component over the injected bound.
    let fixture = new_fixture();
    let mut tar = Tar::new();
    tar.directory(b"Sluice.app/");
    tar.file(b"Sluice.app/abcdef", b"x");
    let limits = ExtractionLimits {
        max_component_bytes: 4,
        ..ExtractionLimits::default()
    };
    assert_error(
        run(&tar.finish(), &fixture, &limits),
        Code::BundleMismatch,
        "archive member path is not a safe bundle-relative path",
        "component bound",
    );
    fixture.assert_no_staging_left("component bound");

    // A link target over the injected bound.
    let fixture = new_fixture();
    let mut tar = Tar::new();
    tar.directory(b"Sluice.app/");
    tar.symlink(b"Sluice.app/link", b"abcdefgh");
    let limits = ExtractionLimits {
        max_link_bytes: 4,
        ..ExtractionLimits::default()
    };
    assert_error(
        run(&tar.finish(), &fixture, &limits),
        Code::BundleMismatch,
        "archive link target is not a safe relative path",
        "link bound",
    );
    fixture.assert_no_staging_left("link bound");

    // A PAX payload over the injected bound.
    let fixture = new_fixture();
    let mut tar = Tar::new();
    tar.directory(b"Sluice.app/");
    tar.pax(&[&pax_record(b"mtime", b"1795446291.025765")]);
    tar.file(b"Sluice.app/member", b"x");
    let limits = ExtractionLimits {
        max_pax_bytes: 8,
        ..ExtractionLimits::default()
    };
    assert_error(
        run(&tar.finish(), &fixture, &limits),
        Code::TooLarge,
        "archive exceeds extraction bounds",
        "pax bound",
    );
    fixture.assert_no_staging_left("pax bound");

    fixture.assert_untouched("bounds");
}

// --------------------------------------------------------------------------
// Fixed error text
// --------------------------------------------------------------------------

#[test]
fn failures_use_fixed_text_without_archive_bytes() {
    let fixture = new_fixture();
    let mut tar = Tar::new();
    tar.directory(b"Sluice.app/");
    tar.directory(b"Sluice.app/secret-directory-name/");
    tar.symlink(
        b"Sluice.app/secret-directory-name/link",
        b"../../secret-outside-name",
    );
    let error = match run(&tar.finish(), &fixture, &ExtractionLimits::default()) {
        Ok(_) => panic!("escaping link must fail"),
        Err(error) => error,
    };
    let message = error.to_string();
    assert_eq!(
        message,
        "BundleMismatch: archive link target is outside the app bundle"
    );
    for fragment in ["secret-directory-name", "secret-outside-name"] {
        assert!(!message.contains(fragment), "{fragment} in {message}");
    }
    fixture.assert_untouched("fixed error text");
}
