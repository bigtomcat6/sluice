//! Private on-stock macOS verification of a staged `Sluice.app`.
//!
//! This module is deliberately not declared in `main.rs`: it exposes no Tauri
//! command, IPC, launcher or WebView entry and is compiled only by the
//! dedicated `tests/update_bundle.rs` fixture target. A later slice hands a
//! [`VerifiedApp`] to the directory-exchange primitive; nothing here replaces,
//! launches, reads or otherwise inspects the currently installed user App.
//!
//! Only tools that ship with macOS are used: `/usr/bin/codesign`,
//! `/usr/bin/syspolicy_check` and `/usr/bin/plutil`. There is no `spctl`,
//! `xcrun`, Xcode or release-toolchain fallback. Every invocation uses a fixed
//! absolute path, a sanitized environment, a hard deadline and bounded output.
//!
//! Verification order mirrors the release pipeline:
//!
//! 1. `/usr/bin/codesign --verify --strict --deep -R=<requirement> <app>` with
//!    the team and bundle identifier pinned in one Apple requirement.
//! 2. `/usr/bin/syspolicy_check distribution --json -- <app>` must report no
//!    pre-distribution failures.
//! 3. The sealed `Info.plist` is read as typed values through `plutil`; both
//!    XML and binary property lists are accepted. `CFBundlePackageType`,
//!    `CFBundleExecutable`, `CFBundleIdentifier`, the offered marketing
//!    version, `CFBundleVersion` and `LSMinimumSystemVersion` are pinned.
//! 4. Both `Contents/MacOS/sluice-gui` and the App's one Core executable
//!    must be private regular arm64 Mach-O executables. A Sluice App carries
//!    `Contents/MacOS/sluice`; the sealed `release-build.json` must name that
//!    same Core. A pre-Sluice `ModelRouter.app`/`router`/`model-router` tree is
//!    a different package identity and is refused here, never silently mixed
//!    with the new one.
//! 5. The sealed Go Core contract and release build resource must agree on the
//!    full release version, full commit and normalized Go Core code digest.
//!    The actual SHA-256 of the signed Core bytes is measured from the staged
//!    file and returned. The pre-sign `binary_sha256` in a runtime description
//!    is never substituted for that signed-byte measurement.
//!
//! [`inspect_staged_app`] returns the values authenticated by the containing
//! archive signature and this App's Developer ID signature. The native
//! integration may use them to obtain fields that `ReleaseTarget` does not
//! expose. [`verify_staged_app`] additionally requires every explicitly
//! supplied expectation to match and is the only constructor of
//! [`VerifiedApp`], so a mismatch can never yield an installable token.
//!
//! [`inspect_installed_app`] applies the same signed checks to the App that is
//! currently installed, under the ownership policy of a real install instead of
//! the private-staging policy: the App and its members may be root-owned or
//! owned by this user, but still may not be symlinked or group/other writable.
//! The installed parent is bound by the caller (`update::install`); this module
//! only authenticates the bundle at the exact canonical path it is given, and
//! returns an [`InstalledApp`] token that no other constructor can produce.
//!
//! The staged tree is private to the updater. This module still refuses
//! symlinked or non-private members, opens every inspected file with
//! `O_NOFOLLOW`, bounds every read and rechecks the metadata snapshot after the
//! native tools run. Complete replacement safety remains the caller's
//! directory-identity check immediately before the swap.

#![cfg(target_os = "macos")]

use crate::{error::Code, manager::hash::sha256_reader};
use serde::{
    de::{Error as DeError, MapAccess, Visitor},
    Deserialize,
};
use serde_json::Value;
use std::{
    collections::BTreeMap,
    ffi::{OsStr, OsString},
    fmt,
    fs::{self, File, Metadata, OpenOptions},
    io::{self, Read, Write},
    os::unix::{
        fs::{MetadataExt, OpenOptionsExt},
        process::CommandExt,
    },
    path::{Component, Path, PathBuf},
    process::{Command, Stdio},
    thread,
    time::{Duration, Instant},
};

/// The one bundle directory name the release producer writes.
pub(crate) const BUNDLE_NAME: &str = "Sluice.app";
/// The current Sluice bundle identifier pinned in both the plist and the code
/// requirement.
pub(crate) const BUNDLE_IDENTIFIER: &str = "local.sluice.gui";
/// The Apple Developer Team pinned in the code requirement.
pub(crate) const TEAM_ID: &str = "XD63JV858G";
/// The current GUI executable name; the legacy rename boundary does not apply
/// to this executable, so an old alias is not accepted.
pub(crate) const GUI_EXECUTABLE: &str = "sluice-gui";
/// The current Go Core executable name inside the App.
pub(crate) const CORE_EXECUTABLE: &str = "sluice";
/// A previous-generation Core name. It is recognised only to refuse a mixed or
/// stale package explicitly; a new Sluice App never carries it.
pub(crate) const LEGACY_CORE_EXECUTABLE: &str = "router";
/// The release package type.
pub(crate) const PACKAGE_TYPE: &str = "APPL";
/// The release deployment target.
pub(crate) const MINIMUM_SYSTEM_VERSION: &str = "26.0";

/// The exact Apple designated requirement checked by `codesign`.
///
/// This is Apple's Developer ID form: the chain must anchor at Apple, the
/// intermediate must carry the Developer ID CA marker, the leaf must carry the
/// Developer ID Application marker, and the leaf team must be ours.
pub(crate) const CODE_REQUIREMENT: &str = "identifier \"local.sluice.gui\" \
and anchor apple generic \
and certificate 1[field.1.2.840.113635.100.6.2.6] \
and certificate leaf[field.1.2.840.113635.100.6.1.13] \
and certificate leaf[subject.OU] = XD63JV858G";

pub(crate) const CODESIGN: &str = "/usr/bin/codesign";
pub(crate) const SYSPOLICY_CHECK: &str = "/usr/bin/syspolicy_check";
pub(crate) const PLUTIL: &str = "/usr/bin/plutil";

const INFO_PLIST: &str = "Contents/Info.plist";
pub(crate) const GUI_PATH: &str = "Contents/MacOS/sluice-gui";
pub(crate) const CORE_PATH: &str = "Contents/MacOS/sluice";
pub(crate) const LEGACY_CORE_PATH: &str = "Contents/MacOS/router";
const RELEASE_BUILD_PATH: &str = "Contents/Resources/release-build.json";
const CORE_CONTRACT_PATH: &str = "Contents/Resources/core-runtime-contract.json";

const MAX_INFO_BYTES: u64 = 1024 * 1024;
const MAX_RESOURCE_BYTES: u64 = 1024 * 1024;
const MAX_BINARY_BYTES: u64 = 512 * 1024 * 1024;
const MAX_LOAD_COMMANDS_BYTES: usize = 16 * 1024 * 1024;
const MAX_LOAD_COMMANDS: u32 = 4096;

const CODESIGN_TIMEOUT: Duration = Duration::from_secs(60);
const SYSPOLICY_TIMEOUT: Duration = Duration::from_secs(120);
const PLUTIL_TIMEOUT: Duration = Duration::from_secs(10);
const TOOL_OUTPUT_LIMIT: usize = 256 * 1024;
const PLUTIL_OUTPUT_LIMIT: usize = 64 * 1024;
const SYSTEM_PATH: &str = "/usr/bin:/bin:/usr/sbin:/sbin";

const INVALID_EXPECTATION: &str = "expected bundle binding is invalid";
const APP_PATH: &str = "staged app is not an absolute private Sluice.app";
const APP_LAYOUT: &str = "staged app bundle layout is incomplete or unsafe";
const APP_MEMBER: &str = "staged app member is not a private regular file";
const APP_CHANGED: &str = "staged app changed during verification";
const TOOL_MISSING: &str = "required macOS verification tool is unavailable";
const TOOL_START: &str = "macOS verification tool could not be started";
const TOOL_TIMEOUT: &str = "macOS verification tool timed out";
const TOOL_OUTPUT: &str = "macOS verification tool output exceeds its bound";
const TOOL_FAILED: &str = "macOS verification tool failed";
const SIGNATURE_REJECTED: &str = "staged app does not satisfy the pinned Developer ID requirement";
const DISTRIBUTION_REJECTED: &str = "staged app failed the on-device distribution check";
const INFO_FORMAT: &str = "staged app Info.plist is not an XML or binary property list";
const INFO_VALUE: &str = "staged app Info.plist value is missing or not a string";
const BUNDLE_ID_MISMATCH: &str = "staged app bundle identifier does not match";
const EXECUTABLE_MISMATCH: &str = "staged app executable name does not match";
const PACKAGE_MISMATCH: &str = "staged app package type does not match";
const VERSION_MISMATCH: &str = "staged app marketing version does not match";
const BUILD_INVALID: &str = "staged app bundle build is not a valid build number";
const MIN_SYSTEM_MISMATCH: &str = "staged app minimum system version does not match";
const ARCHITECTURE: &str = "staged app executable is not an arm64 macOS Mach-O";
const RELEASE_BUILD_INVALID: &str = "sealed release build identity is invalid";
const CONTRACT_INVALID: &str = "sealed Go Core runtime contract is invalid";
const CODE_DIGEST_MISMATCH: &str = "Go Core contract code digest does not match the release build";
const BINARY_DIGEST_MISMATCH: &str =
    "Go Core signed bytes digest does not match the expected binding";
const EXPECTED_VERSION_MISMATCH: &str = "release version does not match the expected binding";
const EXPECTED_COMMIT_MISMATCH: &str = "release commit does not match the expected binding";
const EXPECTED_TEAM_MISMATCH: &str = "release team does not match the pinned Developer ID team";
const EXPECTED_BUILD_MISMATCH: &str = "release bundle build does not match the expected binding";
const EXPECTED_CODE_MISMATCH: &str = "Go Core code digest does not match the expected binding";
const CORE_AMBIGUOUS: &str = "staged app does not carry exactly one Core executable";
const CORE_MISSING: &str = "staged app Core executable is missing";
const CORE_RELEASE_MISMATCH: &str = "sealed release build does not name the staged Core executable";

/// A fixed, non-sensitive verification failure.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub(crate) struct BundleError {
    code: Code,
    detail: &'static str,
}

impl BundleError {
    pub(crate) fn new(code: Code, detail: &'static str) -> Self {
        Self { code, detail }
    }

    fn invalid(detail: &'static str) -> Self {
        Self::new(Code::InvalidRequest, detail)
    }

    fn bundle(detail: &'static str) -> Self {
        Self::new(Code::BundleMismatch, detail)
    }

    fn contract(detail: &'static str) -> Self {
        Self::new(Code::AppContractInvalid, detail)
    }

    pub(crate) fn code(self) -> Code {
        self.code
    }

    pub(crate) fn detail(self) -> &'static str {
        self.detail
    }
}

impl fmt::Display for BundleError {
    fn fmt(&self, formatter: &mut fmt::Formatter<'_>) -> fmt::Result {
        write!(formatter, "{}: {}", self.code, self.detail)
    }
}

impl std::error::Error for BundleError {}

/// One completed native tool invocation.
#[derive(Clone, Debug)]
pub(crate) struct ToolOutput {
    pub(crate) success: bool,
    pub(crate) stdout: Vec<u8>,
}

/// The OS boundary. Production always supplies [`SystemRunner`]; fixture tests
/// inject a deterministic runner so they never sign, notarize or launch a real
/// App.
pub(crate) trait Runner {
    fn run(
        &self,
        program: &Path,
        args: &[OsString],
        stdin: Option<&[u8]>,
        timeout: Duration,
        max_output: usize,
    ) -> Result<ToolOutput, BundleError>;
}

/// The only production runner: fixed stock macOS tools, no shell, clean
/// environment, process-group timeout and bounded output.
pub(crate) struct SystemRunner;

impl Runner for SystemRunner {
    fn run(
        &self,
        program: &Path,
        args: &[OsString],
        stdin: Option<&[u8]>,
        timeout: Duration,
        max_output: usize,
    ) -> Result<ToolOutput, BundleError> {
        if !program.is_absolute() {
            return Err(BundleError::new(Code::Unsupported, TOOL_MISSING));
        }
        let mut command = Command::new(program);
        command
            .args(args)
            .env_clear()
            .env("PATH", SYSTEM_PATH)
            .env("LANG", "C")
            .current_dir("/")
            .stdin(if stdin.is_some() {
                Stdio::piped()
            } else {
                Stdio::null()
            })
            .stdout(Stdio::piped())
            .stderr(Stdio::piped())
            .process_group(0);
        let mut child = command.spawn().map_err(|error| match error.kind() {
            io::ErrorKind::NotFound | io::ErrorKind::PermissionDenied => {
                BundleError::new(Code::Unsupported, TOOL_MISSING)
            }
            _ => BundleError::new(Code::Io, TOOL_START),
        })?;

        let stdout = child
            .stdout
            .take()
            .ok_or(BundleError::new(Code::Io, TOOL_START))?;
        let stderr = child
            .stderr
            .take()
            .ok_or(BundleError::new(Code::Io, TOOL_START))?;
        let writer = stdin.map(|bytes| {
            let bytes = bytes.to_vec();
            let mut pipe = child.stdin.take().expect("piped stdin was configured");
            thread::spawn(move || {
                // A tool that exits before reading stdin is reported by its
                // status; write failure is not itself the verification result.
                let _ = pipe.write_all(&bytes);
            })
        });
        let stdout_reader = thread::spawn(move || read_bounded(stdout, max_output));
        let stderr_reader = thread::spawn(move || read_bounded(stderr, max_output));

        let deadline = Instant::now() + timeout;
        let status = loop {
            match child.try_wait() {
                Ok(Some(status)) => break Some(status),
                Ok(None) => {}
                Err(_) => {
                    terminate(&mut child);
                    if let Some(writer) = writer {
                        let _ = writer.join();
                    }
                    let _ = stdout_reader.join();
                    let _ = stderr_reader.join();
                    return Err(BundleError::new(Code::Io, TOOL_FAILED));
                }
            }
            if Instant::now() >= deadline {
                terminate(&mut child);
                break None;
            }
            thread::sleep(Duration::from_millis(5));
        };
        if let Some(writer) = writer {
            let _ = writer.join();
        }
        let (stdout, stdout_over) = stdout_reader
            .join()
            .map_err(|_| BundleError::new(Code::Io, TOOL_FAILED))?;
        let (_, stderr_over) = stderr_reader
            .join()
            .map_err(|_| BundleError::new(Code::Io, TOOL_FAILED))?;
        let Some(status) = status else {
            return Err(BundleError::new(Code::Timeout, TOOL_TIMEOUT));
        };
        if stdout_over || stderr_over {
            return Err(BundleError::new(Code::TooLarge, TOOL_OUTPUT));
        }
        Ok(ToolOutput {
            success: status.success(),
            stdout,
        })
    }
}

fn terminate(child: &mut std::process::Child) {
    // `process_group(0)` makes the child the leader of its own process group,
    // so a killed tool cannot leave a descendant holding a pipe.
    unsafe {
        libc::kill(-(child.id() as i32), libc::SIGKILL);
    }
    let _ = child.wait();
}

/// Read at most `limit` bytes while draining the pipe to EOF.
fn read_bounded(mut reader: impl Read, limit: usize) -> (Vec<u8>, bool) {
    let mut raw = Vec::new();
    let mut buffer = [0u8; 8192];
    let mut overflow = false;
    loop {
        match reader.read(&mut buffer) {
            Ok(0) => break,
            Ok(read) => {
                let remaining = limit.saturating_sub(raw.len());
                let take = read.min(remaining);
                raw.extend_from_slice(&buffer[..take]);
                if take < read {
                    overflow = true;
                }
            }
            Err(error) if error.kind() == io::ErrorKind::Interrupted => continue,
            Err(_) => {
                overflow = true;
                break;
            }
        }
    }
    (raw, overflow)
}

/// The expectations the native integration can pin today.
///
/// `version`, `commit` and `team_id` come from the selected `ReleaseTarget`.
/// `bundle_build`, the Go Core code digest and the signed Core bytes digest are
/// not exposed by `ReleaseTarget`; when an authenticated source provides them,
/// set them explicitly. When they are not yet available, leave them `None`;
/// [`inspect_staged_app`] returns the authenticated values for later binding.
pub(crate) struct ExpectedBundle<'a> {
    version: &'a str,
    commit: &'a str,
    team_id: &'a str,
    bundle_build: Option<&'a str>,
    core_code_sha256: Option<&'a str>,
    core_binary_sha256: Option<&'a str>,
}

impl<'a> ExpectedBundle<'a> {
    pub(crate) fn new(
        version: &'a str,
        commit: &'a str,
        team_id: &'a str,
    ) -> Result<Self, BundleError> {
        let expected = Self {
            version,
            commit,
            team_id,
            bundle_build: None,
            core_code_sha256: None,
            core_binary_sha256: None,
        };
        expected.validate()?;
        Ok(expected)
    }

    pub(crate) fn with_bundle_build(mut self, value: &'a str) -> Result<Self, BundleError> {
        if !valid_build_number(value) {
            return Err(BundleError::invalid(INVALID_EXPECTATION));
        }
        self.bundle_build = Some(value);
        Ok(self)
    }

    pub(crate) fn with_core_code_sha256(mut self, value: &'a str) -> Result<Self, BundleError> {
        if !valid_sha256(value) {
            return Err(BundleError::invalid(INVALID_EXPECTATION));
        }
        self.core_code_sha256 = Some(value);
        Ok(self)
    }

    pub(crate) fn with_core_binary_sha256(mut self, value: &'a str) -> Result<Self, BundleError> {
        if !valid_sha256(value) {
            return Err(BundleError::invalid(INVALID_EXPECTATION));
        }
        self.core_binary_sha256 = Some(value);
        Ok(self)
    }

    fn validate(&self) -> Result<(), BundleError> {
        if !valid_version(self.version)
            || !valid_commit(self.commit)
            || self.team_id.len() != TEAM_ID.len()
            || !self
                .team_id
                .bytes()
                .all(|byte| byte.is_ascii_digit() || byte.is_ascii_uppercase())
            || self
                .bundle_build
                .is_some_and(|value| !valid_build_number(value))
            || self
                .core_code_sha256
                .is_some_and(|value| !valid_sha256(value))
            || self
                .core_binary_sha256
                .is_some_and(|value| !valid_sha256(value))
        {
            return Err(BundleError::invalid(INVALID_EXPECTATION));
        }
        if self.team_id != TEAM_ID {
            return Err(BundleError::new(Code::TeamMismatch, EXPECTED_TEAM_MISMATCH));
        }
        Ok(())
    }
}

/// The exact identity of the App that is currently installed at the supported
/// location. All values are required: a signed App that was rebuilt, replaced
/// or re-signed for a different release must never be treated as the old side
/// of a confirmed update.
///
/// The team and bundle identifier are not fields: they are pinned by
/// [`CODE_REQUIREMENT`] and the sealed `Info.plist` check for every App.
pub(crate) struct ExpectedInstalled<'a> {
    version: &'a str,
    commit: &'a str,
    bundle_build: &'a str,
    core_binary_sha256: &'a str,
}

impl<'a> ExpectedInstalled<'a> {
    pub(crate) fn new(
        version: &'a str,
        commit: &'a str,
        bundle_build: &'a str,
        core_binary_sha256: &'a str,
    ) -> Result<Self, BundleError> {
        if !valid_version(version)
            || !valid_commit(commit)
            || !valid_build_number(bundle_build)
            || !valid_sha256(core_binary_sha256)
        {
            return Err(BundleError::invalid(INVALID_EXPECTATION));
        }
        Ok(Self {
            version,
            commit,
            bundle_build,
            core_binary_sha256,
        })
    }
}

/// Values read from a bundle that already passed every on-stock check.
///
/// None of the fields can be constructed directly by a caller. In particular,
/// `core_binary_sha256` is the SHA-256 of the exact signed Core bytes on disk,
/// not the pre-sign value frozen in a runtime description.
#[derive(Debug)]
pub(crate) struct BoundBundle {
    app_path: PathBuf,
    app_node: (u64, u64),
    version: String,
    commit: String,
    bundle_build: String,
    team_id: String,
    core: BoundCore,
}

impl BoundBundle {
    pub(crate) fn app_path(&self) -> &Path {
        &self.app_path
    }

    /// Device and inode of the App directory captured by the verification
    /// snapshot. A directory pin can prove the exchange moves this same bundle.
    pub(crate) fn app_node(&self) -> (u64, u64) {
        self.app_node
    }

    pub(crate) fn version(&self) -> &str {
        &self.version
    }

    pub(crate) fn marketing_version(&self) -> &str {
        marketing_version(&self.version)
    }

    /// The numeric patch of the validated stable `0.1.x` version. `None` means
    /// the sealed value is outside the numeric range this client compares, and
    /// an install entry must refuse to treat it as an upgrade.
    pub(crate) fn release_patch(&self) -> Option<u64> {
        self.version.strip_prefix("0.1.")?.parse().ok()
    }

    pub(crate) fn commit(&self) -> &str {
        &self.commit
    }

    pub(crate) fn bundle_build(&self) -> &str {
        &self.bundle_build
    }

    pub(crate) fn team_id(&self) -> &str {
        &self.team_id
    }

    pub(crate) fn core(&self) -> &BoundCore {
        &self.core
    }
}

#[derive(Debug)]
pub(crate) struct BoundCore {
    version: String,
    commit: String,
    code_sha256: String,
    binary_sha256: String,
    build_id: String,
    minimum_system: String,
    architecture: String,
}

impl BoundCore {
    pub(crate) fn version(&self) -> &str {
        &self.version
    }

    pub(crate) fn commit(&self) -> &str {
        &self.commit
    }

    /// The normalized unsigned Mach-O digest recorded by the sealed resource.
    pub(crate) fn code_sha256(&self) -> &str {
        &self.code_sha256
    }

    /// The actual SHA-256 of the staged signed Core executable bytes.
    pub(crate) fn binary_sha256(&self) -> &str {
        &self.binary_sha256
    }

    pub(crate) fn build_id(&self) -> &str {
        &self.build_id
    }

    pub(crate) fn minimum_system(&self) -> &str {
        &self.minimum_system
    }

    pub(crate) fn architecture(&self) -> &str {
        &self.architecture
    }
}

/// The only installable outcome. It can be produced only by
/// [`verify_staged_app`] after every expected value matched the bound bundle.
#[derive(Debug)]
pub(crate) struct VerifiedApp {
    bound: BoundBundle,
}

impl VerifiedApp {
    pub(crate) fn bound(&self) -> &BoundBundle {
        &self.bound
    }

    pub(crate) fn app_path(&self) -> &Path {
        self.bound.app_path()
    }

    /// Device and inode of the verified staged App directory.
    pub(crate) fn app_node(&self) -> (u64, u64) {
        self.bound.app_node()
    }
}

/// The App that is currently installed at a supported location.
///
/// Only [`inspect_installed_app`] constructs this token: the App must satisfy
/// the same Apple requirement, bundle identifier, architecture and sealed
/// resource checks as a staged candidate, at the exact canonical bundle path
/// the caller names. It carries the measured signed identity so the install
/// entry can record which old App it replaces.
#[derive(Debug)]
pub(crate) struct InstalledApp {
    bound: BoundBundle,
}

impl InstalledApp {
    pub(crate) fn bound(&self) -> &BoundBundle {
        &self.bound
    }

    pub(crate) fn app_path(&self) -> &Path {
        self.bound.app_path()
    }

    /// Device and inode of the verified App directory.
    pub(crate) fn app_node(&self) -> (u64, u64) {
        self.bound.app_node()
    }
}

/// Inspect and authenticate a staged App without external expectations.
///
/// This is the focused verifier that can supply fields `ReleaseTarget` does not
/// expose. It still refuses any malformed, unsigned, non-Developer-ID,
/// non-arm64, or distribution-ineligible bundle.
pub(crate) fn inspect_staged_app(app: &Path) -> Result<BoundBundle, BundleError> {
    inspect_staged_app_with_runner(app, &SystemRunner)
}

pub(crate) fn inspect_staged_app_with_runner(
    app: &Path,
    runner: &dyn Runner,
) -> Result<BoundBundle, BundleError> {
    inspect_app_with_runner(app, runner, AppTrust::Staging)
}

/// Authenticate the App already installed at `app` under the installed-App
/// ownership policy, without external expectations. The path must be the exact
/// canonical `<applications>/Sluice.app`; the caller separately binds the
/// parent directory through `update::install`'s location policy. This yields
/// measured facts only — an installable old-App token requires
/// [`verify_installed_app`] and a pinned identity.
pub(crate) fn inspect_installed_app(app: &Path) -> Result<BoundBundle, BundleError> {
    inspect_installed_app_with_runner(app, &SystemRunner)
}

pub(crate) fn inspect_installed_app_with_runner(
    app: &Path,
    runner: &dyn Runner,
) -> Result<BoundBundle, BundleError> {
    inspect_app_with_runner(app, runner, AppTrust::Installed)
}

/// Authenticate the installed App and require its measured signed identity to
/// be exactly the pinned old identity. This is the only way to produce an
/// [`InstalledApp`] for a confirmed replacement.
pub(crate) fn verify_installed_app(
    app: &Path,
    expected: &ExpectedInstalled<'_>,
) -> Result<InstalledApp, BundleError> {
    verify_installed_app_with_runner(app, expected, &SystemRunner)
}

pub(crate) fn verify_installed_app_with_runner(
    app: &Path,
    expected: &ExpectedInstalled<'_>,
    runner: &dyn Runner,
) -> Result<InstalledApp, BundleError> {
    let bound = inspect_installed_app_with_runner(app, runner)?;
    if bound.version != expected.version {
        return Err(BundleError::bundle(EXPECTED_VERSION_MISMATCH));
    }
    if bound.commit != expected.commit {
        return Err(BundleError::bundle(EXPECTED_COMMIT_MISMATCH));
    }
    if bound.bundle_build != expected.bundle_build {
        return Err(BundleError::bundle(EXPECTED_BUILD_MISMATCH));
    }
    if bound.core().binary_sha256() != expected.core_binary_sha256 {
        return Err(BundleError::new(
            Code::BinaryDigestMismatch,
            BINARY_DIGEST_MISMATCH,
        ));
    }
    Ok(InstalledApp { bound })
}

/// Which ownership policy applies to the App root and its members.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
enum AppTrust {
    /// A tree this updater just extracted below its own private staging.
    Staging,
    /// A tree already installed at a supported location. Root-owned installs
    /// are expected; the caller binds the parent directory.
    Installed,
}

/// The App's one Core executable.
struct CoreExecutable {
    name: &'static str,
    relative: &'static str,
}

/// Resolve the one Core executable the App carries. A new Sluice App uses
/// `sluice`; a previous `router` name is recognised only to refuse the package
/// explicitly. Both names present (including a symlink or hardlink alias) are
/// ambiguous, and so is neither name, so every rejected App is refused before
/// any native tool runs. This is a product-identity boundary, not a fallback.
fn select_core(app: &Path) -> Result<CoreExecutable, BundleError> {
    let current_present = core_path_present(&app.join(CORE_PATH))?;
    let legacy_present = core_path_present(&app.join(LEGACY_CORE_PATH))?;
    match (current_present, legacy_present) {
        (true, false) => Ok(CoreExecutable {
            name: CORE_EXECUTABLE,
            relative: CORE_PATH,
        }),
        (true, true) => Err(BundleError::bundle(CORE_AMBIGUOUS)),
        (false, _) => Err(BundleError::bundle(CORE_MISSING)),
    }
}

fn core_path_present(path: &Path) -> Result<bool, BundleError> {
    match fs::symlink_metadata(path) {
        Ok(_) => Ok(true),
        Err(error) if error.kind() == io::ErrorKind::NotFound => Ok(false),
        Err(_) => Err(BundleError::bundle(APP_LAYOUT)),
    }
}

fn inspect_app_with_runner(
    app: &Path,
    runner: &dyn Runner,
    trust: AppTrust,
) -> Result<BoundBundle, BundleError> {
    let app = app_root(app, trust)?;
    let core = select_core(&app)?;
    let snapshot = Snapshot::capture(&app, core.relative)?;

    // Pin the complete signer identity before trusting any bundle member.
    verify_code_signature(&app, runner)?;
    verify_distribution(&app, runner)?;

    let info = read_info_plist(&app, runner, trust)?;
    verify_executable(&app.join(GUI_PATH), trust)?;
    verify_executable(&app.join(core.relative), trust)?;
    let core_binary_sha256 = hash_private_file(&app.join(core.relative), trust)?;

    let build = read_release_build(&app, trust)?;
    let contract = read_core_contract(&app, trust)?;

    if build.version != contract.version
        || marketing_version(&contract.version) != info.marketing_version
        || build.commit != contract.commit
        || !valid_version(&contract.version)
        || !valid_commit(&contract.commit)
    {
        return Err(BundleError::contract(RELEASE_BUILD_INVALID));
    }
    if contract.os != "darwin"
        || contract.arch != "arm64"
        || contract.min_system != MINIMUM_SYSTEM_VERSION
    {
        return Err(BundleError::contract(CONTRACT_INVALID));
    }
    // The sealed build must name the one Core the App actually carries. The
    // read step already proved exactly one Core name is present; this binds
    // that name to the measured executable and its digest.
    let build_core_name =
        release_core_name(&build).ok_or(BundleError::contract(RELEASE_BUILD_INVALID))?;
    if build_core_name != core.name {
        return Err(BundleError::bundle(CORE_RELEASE_MISMATCH));
    }
    let Some(build_core_code) = build.binaries.get(core.name) else {
        return Err(BundleError::contract(RELEASE_BUILD_INVALID));
    };
    if !valid_sha256(build_core_code)
        || !build
            .binaries
            .get(GUI_EXECUTABLE)
            .is_some_and(|value| valid_sha256(value))
    {
        return Err(BundleError::contract(RELEASE_BUILD_INVALID));
    }
    if contract.code_sha256 != *build_core_code {
        return Err(BundleError::new(
            Code::ExecutableDigestMismatch,
            CODE_DIGEST_MISMATCH,
        ));
    }

    snapshot.verify_unchanged(&app)?;
    // A member that appeared or vanished during the native tools must not
    // leave the chosen Core name ambiguous after authentication.
    if select_core(&app)?.name != core.name {
        return Err(BundleError::bundle(APP_CHANGED));
    }

    let build_id = format!("{}-{}", contract.commit, core_binary_sha256);
    Ok(BoundBundle {
        app_path: app,
        app_node: snapshot.root_node(),
        version: contract.version.clone(),
        commit: contract.commit.clone(),
        bundle_build: info.bundle_build,
        team_id: TEAM_ID.to_owned(),
        core: BoundCore {
            version: contract.version,
            commit: contract.commit,
            code_sha256: contract.code_sha256,
            binary_sha256: core_binary_sha256,
            build_id,
            minimum_system: contract.min_system,
            architecture: contract.arch,
        },
    })
}

/// Verify a staged App against the explicit native expectation and return the
/// installable token only when every supplied value matches.
pub(crate) fn verify_staged_app(
    app: &Path,
    expected: &ExpectedBundle<'_>,
) -> Result<VerifiedApp, BundleError> {
    verify_staged_app_with_runner(app, expected, &SystemRunner)
}

pub(crate) fn verify_staged_app_with_runner(
    app: &Path,
    expected: &ExpectedBundle<'_>,
    runner: &dyn Runner,
) -> Result<VerifiedApp, BundleError> {
    expected.validate()?;
    let bound = inspect_staged_app_with_runner(app, runner)?;
    if bound.version != expected.version {
        return Err(BundleError::bundle(EXPECTED_VERSION_MISMATCH));
    }
    if bound.commit != expected.commit {
        return Err(BundleError::bundle(EXPECTED_COMMIT_MISMATCH));
    }
    if bound.team_id != expected.team_id {
        return Err(BundleError::new(Code::TeamMismatch, EXPECTED_TEAM_MISMATCH));
    }
    if expected
        .bundle_build
        .is_some_and(|value| value != bound.bundle_build)
    {
        return Err(BundleError::bundle(EXPECTED_BUILD_MISMATCH));
    }
    if expected
        .core_code_sha256
        .is_some_and(|value| value != bound.core.code_sha256)
    {
        return Err(BundleError::new(
            Code::ExecutableDigestMismatch,
            EXPECTED_CODE_MISMATCH,
        ));
    }
    if expected
        .core_binary_sha256
        .is_some_and(|value| value != bound.core.binary_sha256)
    {
        return Err(BundleError::new(
            Code::BinaryDigestMismatch,
            BINARY_DIGEST_MISMATCH,
        ));
    }
    Ok(VerifiedApp { bound })
}

fn verify_code_signature(app: &Path, runner: &dyn Runner) -> Result<(), BundleError> {
    let args = vec![
        OsString::from("--verify"),
        OsString::from("--strict"),
        OsString::from("--deep"),
        // `codesign -R` with a separate argument reads a requirement file.
        // Inline requirements must be given as one `-R=<requirement>` argv.
        OsString::from(format!("-R={CODE_REQUIREMENT}")),
        OsString::from("--"),
        app.as_os_str().to_owned(),
    ];
    let output = runner.run(
        Path::new(CODESIGN),
        &args,
        None,
        CODESIGN_TIMEOUT,
        TOOL_OUTPUT_LIMIT,
    )?;
    if !output.success {
        return Err(BundleError::new(Code::SignatureInvalid, SIGNATURE_REJECTED));
    }
    Ok(())
}

fn verify_distribution(app: &Path, runner: &dyn Runner) -> Result<(), BundleError> {
    let args = vec![
        OsString::from("distribution"),
        OsString::from("--json"),
        OsString::from("--"),
        app.as_os_str().to_owned(),
    ];
    let output = runner.run(
        Path::new(SYSPOLICY_CHECK),
        &args,
        None,
        SYSPOLICY_TIMEOUT,
        TOOL_OUTPUT_LIMIT,
    )?;
    if !output.success {
        return Err(BundleError::bundle(DISTRIBUTION_REJECTED));
    }
    let report: Value = serde_json::from_slice(&output.stdout)
        .map_err(|_| BundleError::bundle(DISTRIBUTION_REJECTED))?;
    let Some(object) = report.as_object() else {
        return Err(BundleError::bundle(DISTRIBUTION_REJECTED));
    };
    if object.len() != 1
        || object
            .get("output")
            .and_then(Value::as_array)
            .is_none_or(|failures| !failures.is_empty())
    {
        return Err(BundleError::bundle(DISTRIBUTION_REJECTED));
    }
    Ok(())
}

struct InfoPlist {
    marketing_version: String,
    bundle_build: String,
}

fn read_info_plist(
    app: &Path,
    runner: &dyn Runner,
    trust: AppTrust,
) -> Result<InfoPlist, BundleError> {
    let raw = read_private_file(&app.join(INFO_PLIST), MAX_INFO_BYTES, trust)?;
    if !is_xml_or_binary_plist(&raw) {
        return Err(BundleError::bundle(INFO_FORMAT));
    }
    let identifier = plist_string(runner, &raw, "CFBundleIdentifier")?;
    let executable = plist_string(runner, &raw, "CFBundleExecutable")?;
    let package = plist_string(runner, &raw, "CFBundlePackageType")?;
    let marketing_version = plist_string(runner, &raw, "CFBundleShortVersionString")?;
    let bundle_build = plist_string(runner, &raw, "CFBundleVersion")?;
    let minimum_system = plist_string(runner, &raw, "LSMinimumSystemVersion")?;

    if identifier != BUNDLE_IDENTIFIER {
        return Err(BundleError::bundle(BUNDLE_ID_MISMATCH));
    }
    if executable != GUI_EXECUTABLE {
        return Err(BundleError::bundle(EXECUTABLE_MISMATCH));
    }
    if package != PACKAGE_TYPE {
        return Err(BundleError::bundle(PACKAGE_MISMATCH));
    }
    if !valid_version(&marketing_version) {
        return Err(BundleError::bundle(VERSION_MISMATCH));
    }
    if !valid_build_number(&bundle_build) {
        return Err(BundleError::bundle(BUILD_INVALID));
    }
    if minimum_system != MINIMUM_SYSTEM_VERSION {
        return Err(BundleError::bundle(MIN_SYSTEM_MISMATCH));
    }
    Ok(InfoPlist {
        marketing_version,
        bundle_build,
    })
}

fn plist_string(runner: &dyn Runner, plist: &[u8], key: &str) -> Result<String, BundleError> {
    let args = vec![
        OsString::from("-extract"),
        OsString::from(key),
        OsString::from("raw"),
        OsString::from("-expect"),
        OsString::from("string"),
        OsString::from("-o"),
        OsString::from("-"),
        OsString::from("--"),
        // `-` selects stdin; the exact bytes read from the sealed plist are
        // parsed, so a path replacement cannot change the checked values.
        OsString::from("-"),
    ];
    let output = runner.run(
        Path::new(PLUTIL),
        &args,
        Some(plist),
        PLUTIL_TIMEOUT,
        PLUTIL_OUTPUT_LIMIT,
    )?;
    if !output.success {
        return Err(BundleError::bundle(INFO_VALUE));
    }
    let mut value = output.stdout;
    if value.last() == Some(&b'\n') {
        value.pop();
    }
    if value.is_empty() || value.iter().any(|byte| byte.is_ascii_control()) {
        return Err(BundleError::bundle(INFO_VALUE));
    }
    String::from_utf8(value).map_err(|_| BundleError::bundle(INFO_VALUE))
}

fn is_xml_or_binary_plist(raw: &[u8]) -> bool {
    if raw.starts_with(b"bplist00") {
        return true;
    }
    let raw = raw.strip_prefix(b"\xef\xbb\xbf").unwrap_or(raw);
    let start = raw
        .iter()
        .position(|byte| !byte.is_ascii_whitespace())
        .unwrap_or(raw.len());
    let xml = &raw[start..];
    xml.starts_with(b"<?xml") || xml.starts_with(b"<!DOCTYPE") || xml.starts_with(b"<plist")
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct ReleaseBuild {
    version: String,
    commit: String,
    binary_digest_kind: String,
    #[serde(default, rename = "verification")]
    _verification: Value,
    #[serde(default, rename = "toolchains")]
    _toolchains: Value,
    #[serde(deserialize_with = "unique_binaries")]
    binaries: BTreeMap<String, String>,
}

/// Read the sealed binary digest map, refusing a repeated binary name.
///
/// A plain `BTreeMap` silently keeps only the last digest of a repeated JSON
/// key, so the repeated name has to be refused while the map is read. The
/// release reader refuses every repeated key in this document, so the updater
/// must not accept a build the release pipeline would refuse.
fn unique_binaries<'de, D>(deserializer: D) -> Result<BTreeMap<String, String>, D::Error>
where
    D: serde::Deserializer<'de>,
{
    struct BinariesVisitor;

    impl<'de> Visitor<'de> for BinariesVisitor {
        type Value = BTreeMap<String, String>;

        fn expecting(&self, formatter: &mut fmt::Formatter) -> fmt::Result {
            formatter.write_str("a map with one digest per binary name")
        }

        fn visit_map<A>(self, mut entries: A) -> Result<Self::Value, A::Error>
        where
            A: MapAccess<'de>,
        {
            let mut binaries = BTreeMap::new();
            while let Some((name, digest)) = entries.next_entry::<String, String>()? {
                if binaries.insert(name, digest).is_some() {
                    return Err(DeError::custom("repeated binary name"));
                }
            }
            Ok(binaries)
        }
    }

    deserializer.deserialize_map(BinariesVisitor)
}

/// The one Core name in a sealed release build. The Sluice producer writes the
/// current name; a previous-generation `router` key is recognised only to
/// refuse a stale package. An App that records both Core names is ambiguous.
fn release_core_name(build: &ReleaseBuild) -> Option<&'static str> {
    if build.binaries.contains_key(CORE_EXECUTABLE)
        && !build.binaries.contains_key(LEGACY_CORE_EXECUTABLE)
    {
        Some(CORE_EXECUTABLE)
    } else {
        None
    }
}

fn read_release_build(app: &Path, trust: AppTrust) -> Result<ReleaseBuild, BundleError> {
    let raw = read_private_file(&app.join(RELEASE_BUILD_PATH), MAX_RESOURCE_BYTES, trust)?;
    let build: ReleaseBuild =
        serde_json::from_slice(&raw).map_err(|_| BundleError::contract(RELEASE_BUILD_INVALID))?;
    if build.binary_digest_kind != "unsigned_macho_sha256"
        || !valid_version(&build.version)
        || !valid_commit(&build.commit)
        || build.binaries.len() != 2
        || release_core_name(&build).is_none()
        || !build.binaries.contains_key(GUI_EXECUTABLE)
        || !build.binaries.values().all(|value| valid_sha256(value))
    {
        return Err(BundleError::contract(RELEASE_BUILD_INVALID));
    }
    Ok(build)
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct ManagerIpc {
    major: u64,
    minor: u64,
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct ControlContract {
    snapshot: String,
    configuration: String,
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct Formats {
    config_toml: String,
    router_json: String,
    credentials: String,
    session_binding: String,
    migration_ledger_sha256: String,
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct Pairing {
    source_build_id: String,
    evidence: String,
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct CoreContract {
    schema_version: u64,
    version: String,
    commit: String,
    code_sha256: String,
    os: String,
    arch: String,
    min_system: String,
    manager_ipc: ManagerIpc,
    capabilities: Vec<String>,
    control_contract: ControlContract,
    formats: Formats,
    pairing: Pairing,
}

fn read_core_contract(app: &Path, trust: AppTrust) -> Result<CoreContract, BundleError> {
    let raw = read_private_file(&app.join(CORE_CONTRACT_PATH), MAX_RESOURCE_BYTES, trust)?;
    let contract: CoreContract =
        serde_json::from_slice(&raw).map_err(|_| BundleError::contract(CONTRACT_INVALID))?;
    let control = &contract.control_contract;
    let formats = &contract.formats;
    if contract.schema_version != 1
        || contract.manager_ipc.major != 1
        || contract.manager_ipc.minor > u32::MAX as u64
        || contract.capabilities.is_empty()
        || !contract
            .capabilities
            .iter()
            .all(|value| valid_capability(value))
        || control.snapshot != "snapshot-v3-configured-v1"
        || control.configuration != "configuration-v3-v1"
        || !valid_format_id(&formats.config_toml)
        || !valid_format_id(&formats.router_json)
        || !valid_format_id(&formats.credentials)
        || !valid_format_id(&formats.session_binding)
        || !valid_sha256(&formats.migration_ledger_sha256)
        || !valid_pairing(&contract.pairing)
        || !valid_sha256(&contract.code_sha256)
    {
        return Err(BundleError::contract(CONTRACT_INVALID));
    }
    Ok(contract)
}

fn valid_pairing(pairing: &Pairing) -> bool {
    let empty = pairing.source_build_id.is_empty() && pairing.evidence.is_empty();
    if empty {
        return true;
    }
    let Some((commit, binary)) = pairing.source_build_id.split_once('-') else {
        return false;
    };
    valid_commit(commit)
        && valid_sha256(binary)
        && pairing
            .evidence
            .strip_prefix("sha256:")
            .is_some_and(valid_sha256)
}

fn verify_executable(path: &Path, trust: AppTrust) -> Result<(), BundleError> {
    let metadata = member_metadata(path, true, MAX_BINARY_BYTES, trust)?;
    let mut file = open_private_read(path)?;
    let opened = file
        .metadata()
        .map_err(|_| BundleError::bundle(APP_MEMBER))?;
    if identity(&opened) != identity(&metadata) {
        return Err(BundleError::bundle(APP_CHANGED));
    }

    let mut header = [0u8; 32];
    file.read_exact(&mut header)
        .map_err(|_| BundleError::bundle(ARCHITECTURE))?;
    let magic = u32::from_le_bytes(header[0..4].try_into().expect("fixed slice"));
    let cpu_type = u32::from_le_bytes(header[4..8].try_into().expect("fixed slice"));
    let file_type = u32::from_le_bytes(header[12..16].try_into().expect("fixed slice"));
    let commands = u32::from_le_bytes(header[16..20].try_into().expect("fixed slice")) as usize;
    let command_bytes = u32::from_le_bytes(header[20..24].try_into().expect("fixed slice"));
    // Thin 64-bit arm64 Mach-O executable. The Go Core and GUI are both built
    // as arm64 thin binaries; a universal or x86_64 image is not this release.
    if magic != 0xfeedfacf || cpu_type != 0x0100000c || file_type != 2 {
        return Err(BundleError::bundle(ARCHITECTURE));
    }
    if commands == 0
        || commands > MAX_LOAD_COMMANDS as usize
        || command_bytes == 0
        || command_bytes as usize > MAX_LOAD_COMMANDS_BYTES
        || 32u64 + command_bytes as u64 > metadata.len()
    {
        return Err(BundleError::bundle(ARCHITECTURE));
    }
    let mut load_commands = vec![0u8; command_bytes as usize];
    file.read_exact(&mut load_commands)
        .map_err(|_| BundleError::bundle(ARCHITECTURE))?;

    let mut offset = 0usize;
    let mut macos = false;
    for _ in 0..commands {
        if offset + 8 > load_commands.len() {
            return Err(BundleError::bundle(ARCHITECTURE));
        }
        let command = u32::from_le_bytes(
            load_commands[offset..offset + 4]
                .try_into()
                .expect("fixed slice"),
        );
        let length = u32::from_le_bytes(
            load_commands[offset + 4..offset + 8]
                .try_into()
                .expect("fixed slice"),
        ) as usize;
        if length < 8 || offset + length > load_commands.len() {
            return Err(BundleError::bundle(ARCHITECTURE));
        }
        // LC_BUILD_VERSION reports platform macOS (1); LC_VERSION_MIN_MACOSX
        // is the older encoding used by the same Go toolchain.
        if command == 0x32 && length >= 24 {
            let platform = u32::from_le_bytes(
                load_commands[offset + 8..offset + 12]
                    .try_into()
                    .expect("fixed slice"),
            );
            macos |= platform == 1;
        } else if command == 0x24 {
            macos = true;
        }
        offset += length;
    }
    if offset != load_commands.len() || !macos {
        return Err(BundleError::bundle(ARCHITECTURE));
    }
    Ok(())
}

fn app_root(app: &Path, trust: AppTrust) -> Result<PathBuf, BundleError> {
    if !app.is_absolute()
        || app
            .components()
            .any(|component| matches!(component, Component::CurDir | Component::ParentDir))
        || app.file_name() != Some(OsStr::new(BUNDLE_NAME))
    {
        return Err(BundleError::bundle(APP_PATH));
    }
    let metadata = fs::symlink_metadata(app).map_err(|_| BundleError::bundle(APP_PATH))?;
    if metadata.file_type().is_symlink() || !metadata.is_dir() || !trust.owns(&metadata) {
        return Err(BundleError::bundle(APP_PATH));
    }
    let canonical = fs::canonicalize(app).map_err(|_| BundleError::bundle(APP_PATH))?;
    if canonical.file_name() != Some(OsStr::new(BUNDLE_NAME)) {
        return Err(BundleError::bundle(APP_PATH));
    }
    // An installed App must already be named by its canonical path: a symlink
    // in any component would make "the App at this install location" a
    // different tree than the caller's pinned path.
    if trust == AppTrust::Installed && canonical.as_path() != app {
        return Err(BundleError::bundle(APP_PATH));
    }
    let parent = canonical.parent().ok_or(BundleError::bundle(APP_PATH))?;
    let parent_metadata =
        fs::symlink_metadata(parent).map_err(|_| BundleError::bundle(APP_PATH))?;
    // The installed parent is bound by `update::install`'s location policy: the
    // system `/Applications` is root-owned and group-writable through `admin`, so only
    // group/other write on the App itself is refused here. A staged tree must
    // be entirely private instead.
    let parent_trusted = match trust {
        AppTrust::Staging => private_owner(&parent_metadata) && parent_metadata.mode() & 0o077 == 0,
        AppTrust::Installed => {
            let uid = parent_metadata.uid();
            (uid == 0 || uid == unsafe { libc::geteuid() }) && parent_metadata.mode() & 0o002 == 0
        }
    };
    if parent_metadata.file_type().is_symlink() || !parent_metadata.is_dir() || !parent_trusted {
        return Err(BundleError::bundle(APP_PATH));
    }
    for relative in ["Contents", "Contents/MacOS", "Contents/Resources"] {
        let metadata = fs::symlink_metadata(canonical.join(relative))
            .map_err(|_| BundleError::bundle(APP_LAYOUT))?;
        if metadata.file_type().is_symlink()
            || !metadata.is_dir()
            || !trust.owns(&metadata)
            || metadata.mode() & 0o022 != 0
        {
            return Err(BundleError::bundle(APP_LAYOUT));
        }
    }
    Ok(canonical)
}

/// Metadata of one required member, refusing symlinks, non-regular files,
/// empty or oversized files, and an owner/mode the trust policy rejects.
fn member_metadata(
    path: &Path,
    executable: bool,
    limit: u64,
    trust: AppTrust,
) -> Result<Metadata, BundleError> {
    let metadata = fs::symlink_metadata(path).map_err(|_| BundleError::bundle(APP_MEMBER))?;
    if metadata.file_type().is_symlink()
        || !metadata.is_file()
        || !trust.owns(&metadata)
        || metadata.len() == 0
        || metadata.len() > limit
        || (executable && metadata.mode() & 0o111 == 0)
    {
        return Err(BundleError::bundle(APP_MEMBER));
    }
    Ok(metadata)
}

fn private_owner(metadata: &Metadata) -> bool {
    metadata.uid() == unsafe { libc::geteuid() }
        && metadata.mode() & 0o022 == 0
        && metadata.mode() & 0o7000 == 0
}

impl AppTrust {
    /// Whether one inspected member may carry this owner and mode. A staged
    /// tree must be entirely this user's and private; the installed App may be
    /// root-owned, but never group/other writable or setuid-capable.
    fn owns(self, metadata: &Metadata) -> bool {
        match self {
            Self::Staging => private_owner(metadata),
            Self::Installed => {
                let uid = metadata.uid();
                (uid == 0 || uid == unsafe { libc::geteuid() })
                    && metadata.mode() & 0o022 == 0
                    && metadata.mode() & 0o7000 == 0
            }
        }
    }
}

fn open_private_read(path: &Path) -> Result<File, BundleError> {
    OpenOptions::new()
        .read(true)
        .custom_flags(libc::O_NOFOLLOW | libc::O_NONBLOCK | libc::O_CLOEXEC)
        .open(path)
        .map_err(|_| BundleError::bundle(APP_MEMBER))
}

fn read_private_file(path: &Path, limit: u64, trust: AppTrust) -> Result<Vec<u8>, BundleError> {
    let metadata = member_metadata(path, false, limit, trust)?;
    let mut file = open_private_read(path)?;
    let opened = file
        .metadata()
        .map_err(|_| BundleError::bundle(APP_MEMBER))?;
    if identity(&opened) != identity(&metadata) {
        return Err(BundleError::bundle(APP_CHANGED));
    }
    let mut raw = Vec::with_capacity(metadata.len() as usize);
    (&mut file)
        .take(limit + 1)
        .read_to_end(&mut raw)
        .map_err(|_| BundleError::bundle(APP_MEMBER))?;
    if raw.is_empty() || raw.len() as u64 > limit {
        return Err(BundleError::bundle(APP_MEMBER));
    }
    let after = file
        .metadata()
        .map_err(|_| BundleError::bundle(APP_CHANGED))?;
    if identity(&after) != identity(&opened) {
        return Err(BundleError::bundle(APP_CHANGED));
    }
    Ok(raw)
}

fn hash_private_file(path: &Path, trust: AppTrust) -> Result<String, BundleError> {
    let metadata = member_metadata(path, true, MAX_BINARY_BYTES, trust)?;
    let mut file = open_private_read(path)?;
    let opened = file
        .metadata()
        .map_err(|_| BundleError::bundle(APP_MEMBER))?;
    if identity(&opened) != identity(&metadata) {
        return Err(BundleError::bundle(APP_CHANGED));
    }
    let digest = sha256_reader(&mut file).map_err(|_| BundleError::new(Code::Io, APP_MEMBER))?;
    let after = file
        .metadata()
        .map_err(|_| BundleError::bundle(APP_CHANGED))?;
    if identity(&after) != identity(&opened) {
        return Err(BundleError::bundle(APP_CHANGED));
    }
    Ok(digest)
}

fn identity(metadata: &Metadata) -> (u64, u64, u32, u32, u64, i64, i64, i64, i64) {
    (
        metadata.dev(),
        metadata.ino(),
        metadata.mode(),
        metadata.uid(),
        metadata.size(),
        metadata.mtime(),
        metadata.mtime_nsec(),
        metadata.ctime(),
        metadata.ctime_nsec(),
    )
}

struct SnapshotEntry {
    path: PathBuf,
    identity: (u64, u64, u32, u32, u64, i64, i64, i64, i64),
}

struct Snapshot {
    entries: Vec<SnapshotEntry>,
    root: (u64, u64),
}

impl Snapshot {
    fn capture(app: &Path, core: &'static str) -> Result<Self, BundleError> {
        let mut entries = Vec::new();
        let mut root = (0, 0);
        for relative in [
            "",
            "Contents",
            "Contents/MacOS",
            "Contents/Resources",
            INFO_PLIST,
            GUI_PATH,
            core,
            RELEASE_BUILD_PATH,
            CORE_CONTRACT_PATH,
        ] {
            let path = if relative.is_empty() {
                app.to_path_buf()
            } else {
                app.join(relative)
            };
            let metadata =
                fs::symlink_metadata(&path).map_err(|_| BundleError::bundle(APP_LAYOUT))?;
            let identity = identity(&metadata);
            if relative.is_empty() {
                root = (identity.0, identity.1);
            }
            entries.push(SnapshotEntry { path, identity });
        }
        Ok(Self { entries, root })
    }

    /// Device and inode of the App root captured with the snapshot.
    fn root_node(&self) -> (u64, u64) {
        self.root
    }

    fn verify_unchanged(&self, app: &Path) -> Result<(), BundleError> {
        for entry in &self.entries {
            if !entry.path.starts_with(app) {
                return Err(BundleError::bundle(APP_CHANGED));
            }
            let metadata =
                fs::symlink_metadata(&entry.path).map_err(|_| BundleError::bundle(APP_CHANGED))?;
            if identity(&metadata) != entry.identity {
                return Err(BundleError::bundle(APP_CHANGED));
            }
        }
        Ok(())
    }
}

/// The updater only ever offers the stable `0.1.x` channel: the same strict
/// grammar `update::github` applies to the selected release target.
fn valid_version(value: &str) -> bool {
    let Some(digits) = value.strip_prefix("0.1.") else {
        return false;
    };
    !digits.is_empty()
        && digits.len() <= 20
        && (digits == "0" || !digits.starts_with('0'))
        && digits.bytes().all(|byte| byte.is_ascii_digit())
        && value.len() <= 128
}

/// The App's `CFBundleShortVersionString` is the release marketing version.
fn marketing_version(value: &str) -> &str {
    value.split('-').next().unwrap_or(value)
}

fn valid_build_number(value: &str) -> bool {
    !value.is_empty()
        && value.len() <= 9
        && (b'1'..=b'9').contains(&value.as_bytes()[0])
        && value.bytes().all(|byte| byte.is_ascii_digit())
}

fn valid_commit(value: &str) -> bool {
    value.len() == 40
        && value
            .bytes()
            .all(|byte| byte.is_ascii_digit() || (b'a'..=b'f').contains(&byte))
}

fn valid_sha256(value: &str) -> bool {
    value.len() == 64
        && value
            .bytes()
            .all(|byte| byte.is_ascii_digit() || (b'a'..=b'f').contains(&byte))
}

fn valid_capability(value: &str) -> bool {
    (1..=64).contains(&value.len())
        && value
            .bytes()
            .all(|byte| byte.is_ascii_lowercase() || byte.is_ascii_digit() || byte == b'_')
}

fn valid_format_id(value: &str) -> bool {
    !value.is_empty()
        && value.len() <= 128
        && value.bytes().all(|byte| {
            byte.is_ascii_lowercase()
                || byte.is_ascii_digit()
                || matches!(byte, b'.' | b'_' | b'+' | b'-')
        })
}
