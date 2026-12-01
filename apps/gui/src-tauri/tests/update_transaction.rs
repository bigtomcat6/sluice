#![cfg(target_os = "macos")]

//! Offline fixture tests for the bounded native App-replacement controller.
//!
//! Every fixture lives under its own temporary root: a synthetic installed App
//! below `home/Applications`, a private intent directory and a deterministic
//! verifier. Nothing here touches a real App, `/Applications`, the Keychain, the
//! network, a real release pin or the user's own state. The controller is
//! compiled here only and is not registered as a Tauri command.
//!
//! The exchange boundary is injected so the test can return the exact evidence
//! the reviewed install entry produces — a test-only stand-in for a successful
//! receipt, or an install error — without signing or replacing anything. The measured running
//! identity still comes from the real installed-App verifier, and every intent
//! write goes through the real durable store.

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
#[path = "../src/update/intent.rs"]
#[allow(dead_code)]
mod intent;
#[path = "../src/update/prepare.rs"]
#[allow(dead_code)]
mod prepare;
#[path = "../src/update/signature.rs"]
#[allow(dead_code)]
mod signature;
#[path = "../src/update/transaction.rs"]
#[allow(dead_code)]
mod transaction;
#[path = "../src/update/trusted_key.rs"]
mod trusted_key;

use bundle::{
    BundleError, Runner, ToolOutput, BUNDLE_IDENTIFIER, CODESIGN, GUI_EXECUTABLE,
    MINIMUM_SYSTEM_VERSION, PLUTIL, SYSPOLICY_CHECK,
};
use error::Code;
use github::Version;
use install::{SwapFailure, SwapFailureKind, SwapState};
use intent::{
    BackupLocator, Inspect, IntentStore, OwnerOutcome, Phase, SyncedInstall, RECORD_FILE,
};
use std::{
    cell::RefCell,
    fs::{self, Permissions},
    os::unix::fs::PermissionsExt,
    path::{Path, PathBuf},
    time::Duration,
};
use tempfile::{Builder, TempDir};
use transaction::{
    measure_running_install_at, record_restart_requested, run_transaction, CandidateFacts,
    ObservedInstall, ReplaceRefusal, ReplaceResult,
};

const OLD_VERSION: &str = "0.1.29";
const OLD_BUILD: &str = "49";
const OLD_COMMIT: &str = "cccccccccccccccccccccccccccccccccccccccc";
const OLD_CORE_CODE: &str = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa";
const OLD_GUI_CODE: &str = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb";
const NEW_VERSION: &str = "0.1.30";
const NEW_BUILD_ID: &str = concat!(
    "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa-",
    "ed7451a356c4e23de4168105420896ec113b3fecb5e29f3abec82883382362ba"
);
const OPERATION: &str = "op-transaction-0000000001";
const OTHER_OPERATION: &str = "op-transaction-0000000002";
const SYSTEM: &str = "26.0";

// --------------------------------------------------------------------------
// Synthetic installed App under a temporary home
// --------------------------------------------------------------------------

struct Fixture {
    _root: TempDir,
    base: PathBuf,
    home: PathBuf,
    store_root: PathBuf,
    app: PathBuf,
}

impl Fixture {
    fn new() -> Self {
        let root = Builder::new()
            .prefix("mr-transaction-fixture-")
            .tempdir()
            .expect("temporary fixture root");
        // `tempfile` reports `/var/...`, whose `/var` component is a symlink to
        // `/private/var`; both the installed-App and the intent store refuse a
        // followed component.
        let base = fs::canonicalize(root.path()).expect("canonical fixture root");
        let home = base.join("home");
        fs::create_dir(&home).expect("fixture home");
        fs::set_permissions(&home, Permissions::from_mode(0o700)).expect("private fixture home");
        let applications = home.join("Applications");
        fs::create_dir(&applications).expect("fixture Applications");
        fs::set_permissions(&applications, Permissions::from_mode(0o700))
            .expect("private fixture Applications");
        let app = applications.join("Sluice.app");
        write_app(&app, OLD_VERSION, OLD_BUILD, OLD_COMMIT, &core_bytes());
        let store_root = base.join("client-update");
        Self {
            _root: root,
            base,
            home,
            store_root,
            app,
        }
    }

    fn store(&self) -> IntentStore {
        IntentStore::new(&self.store_root).expect("fixture intent store")
    }

    fn installed(&self) -> ObservedInstall {
        measure_running_install_at(&self.app, &self.home, Some(SYSTEM), &runner())
            .expect("the fixture App is a supported installed App")
    }

    fn installed_on(&self, system_version: Option<&str>) -> ObservedInstall {
        measure_running_install_at(&self.app, &self.home, system_version, &runner())
            .expect("the fixture App is a supported installed App")
    }

    fn evidence(&self, staging: &Path) -> SyncedInstall {
        SyncedInstall::fixture(&self.app, backup(staging))
    }
}

fn core_bytes() -> Vec<u8> {
    // A valid thin arm64 Mach-O, like the GUI executable, with a distinct
    // trailing marker so the measured Core digest is unique to this fixture.
    let mut raw = macho();
    raw.extend(b"synthetic-signed-core-bytes-for-the-transaction-fixture");
    raw
}

fn hex(bytes: &[u8]) -> String {
    hash::sha256_bytes(bytes)
        .iter()
        .map(|byte| format!("{byte:02x}"))
        .collect()
}

fn write_app(app: &Path, version: &str, build: &str, commit: &str, core: &[u8]) {
    fs::create_dir_all(app.join("Contents/MacOS")).expect("App MacOS");
    fs::create_dir_all(app.join("Contents/Resources")).expect("App Resources");
    for path in [
        app,
        &app.join("Contents"),
        &app.join("Contents/MacOS"),
        &app.join("Contents/Resources"),
    ] {
        fs::set_permissions(path, Permissions::from_mode(0o755)).expect("App directory");
    }
    write_mode(
        &app.join("Contents/Info.plist"),
        info_plist(version, build).as_bytes(),
        0o644,
    );
    write_mode(&app.join("Contents/MacOS/sluice-gui"), &macho(), 0o755);
    write_mode(&app.join("Contents/MacOS/sluice"), core, 0o755);
    write_mode(
        &app.join("Contents/Resources/release-build.json"),
        release_build(version, commit, OLD_CORE_CODE, OLD_GUI_CODE).as_bytes(),
        0o644,
    );
    write_mode(
        &app.join("Contents/Resources/core-runtime-contract.json"),
        core_contract(version, commit, OLD_CORE_CODE).as_bytes(),
        0o644,
    );
}

fn write_mode(path: &Path, contents: &[u8], mode: u32) {
    fs::write(path, contents).expect("fixture file");
    fs::set_permissions(path, Permissions::from_mode(mode)).expect("fixture file mode");
}

/// A minimal thin arm64 Mach-O, the same shape the release producer emits.
fn macho() -> Vec<u8> {
    let mut raw = Vec::new();
    raw.extend(0xfeedfacf_u32.to_le_bytes());
    raw.extend(0x0100000c_u32.to_le_bytes());
    raw.extend(0_u32.to_le_bytes());
    raw.extend(2_u32.to_le_bytes());
    raw.extend(1_u32.to_le_bytes());
    raw.extend(24_u32.to_le_bytes());
    raw.extend(0_u32.to_le_bytes());
    raw.extend(0_u32.to_le_bytes());
    raw.extend(0x32_u32.to_le_bytes());
    raw.extend(24_u32.to_le_bytes());
    raw.extend(1_u32.to_le_bytes());
    raw.extend((26_u32 << 16).to_le_bytes());
    raw.extend((26_u32 << 16).to_le_bytes());
    raw.extend(0_u32.to_le_bytes());
    raw
}

fn info_plist(version: &str, build: &str) -> String {
    format!(
        "<?xml version=\"1.0\" encoding=\"UTF-8\"?>\n<plist version=\"1.0\"><dict>\
<key>CFBundleIdentifier</key><string>{BUNDLE_IDENTIFIER}</string>\
<key>CFBundleExecutable</key><string>{GUI_EXECUTABLE}</string>\
<key>CFBundlePackageType</key><string>APPL</string>\
<key>CFBundleShortVersionString</key><string>{version}</string>\
<key>CFBundleVersion</key><string>{build}</string>\
<key>LSMinimumSystemVersion</key><string>{MINIMUM_SYSTEM_VERSION}</string>\
</dict></plist>\n"
    )
}

fn release_build(version: &str, commit: &str, core: &str, gui: &str) -> String {
    format!(
        r#"{{"version":"{version}","commit":"{commit}","binary_digest_kind":"unsigned_macho_sha256","binaries":{{"sluice":"{core}","sluice-gui":"{gui}"}}}}"#
    )
}

fn core_contract(version: &str, commit: &str, code: &str) -> String {
    let ledger = "f".repeat(64);
    format!(
        r#"{{"schema_version":1,"version":"{version}","commit":"{commit}","code_sha256":"{code}",
"os":"darwin","arch":"arm64","min_system":"{MINIMUM_SYSTEM_VERSION}","manager_ipc":{{"major":1,"minor":0}},
"capabilities":["idle_stop","activate","force_stop","manager_owned_custom_v1",
"manager_handoff_claim_v1","manager_operation_result_v1"],
"control_contract":{{"snapshot":"snapshot-v3-configured-v1","configuration":"configuration-v3-v1"}},
"formats":{{"config_toml":"toml-v4","credentials":"env-v1",
"migration_ledger_sha256":"{ledger}","router_json":"router-json-v7+system-one-v1",
"session_binding":"configured-session-bindings-v1"}},
"pairing":{{"source_build_id":"","evidence":""}}}}"#
    )
}

// --------------------------------------------------------------------------
// Recording OS runner
// --------------------------------------------------------------------------

#[derive(Clone, Debug)]
struct Call {
    program: PathBuf,
    args: Vec<std::ffi::OsString>,
}

type Handler = Box<dyn FnMut(&Call) -> Result<ToolOutput, BundleError>>;

struct FakeRunner {
    handler: RefCell<Handler>,
    calls: RefCell<Vec<Call>>,
}

impl Runner for FakeRunner {
    fn run(
        &self,
        program: &Path,
        args: &[std::ffi::OsString],
        _stdin: Option<&[u8]>,
        _timeout: Duration,
        _max_output: usize,
    ) -> Result<ToolOutput, BundleError> {
        let call = Call {
            program: program.to_path_buf(),
            args: args.to_vec(),
        };
        self.calls.borrow_mut().push(call.clone());
        (self.handler.borrow_mut())(&call)
    }
}

fn ok(stdout: &[u8]) -> ToolOutput {
    ToolOutput {
        success: true,
        stdout: stdout.to_vec(),
    }
}

/// Answers Apple's signature, distribution and plist checks for the fixture
/// installed App. No real signing happens.
fn runner() -> FakeRunner {
    runner_for_release(OLD_VERSION, OLD_BUILD)
}

fn runner_for_release(version: &'static str, build: &'static str) -> FakeRunner {
    FakeRunner {
        handler: RefCell::new(Box::new(move |call| {
            match call.program.to_str().unwrap_or("") {
                CODESIGN => Ok(ok(b"")),
                SYSPOLICY_CHECK => Ok(ok(br#"{"output": []}"#)),
                PLUTIL => {
                    let key = call
                        .args
                        .get(1)
                        .and_then(|value| value.to_str())
                        .unwrap_or("");
                    let value = match key {
                        "CFBundleIdentifier" => BUNDLE_IDENTIFIER,
                        "CFBundleExecutable" => GUI_EXECUTABLE,
                        "CFBundlePackageType" => "APPL",
                        "CFBundleShortVersionString" => version,
                        "CFBundleVersion" => build,
                        "LSMinimumSystemVersion" => MINIMUM_SYSTEM_VERSION,
                        _ => {
                            return Err(BundleError::new(
                                Code::BundleMismatch,
                                "unexpected Info.plist key",
                            ))
                        }
                    };
                    Ok(ok(value.as_bytes()))
                }
                _ => Err(BundleError::new(
                    Code::Unsupported,
                    "unexpected verification tool",
                )),
            }
        })),
        calls: RefCell::new(Vec::new()),
    }
}

// --------------------------------------------------------------------------
// Candidate and exchange fixtures
// --------------------------------------------------------------------------

fn candidate(system: &str) -> CandidateFacts {
    CandidateFacts::fixture(
        Version::stable(30),
        bundle::TEAM_ID,
        NEW_VERSION,
        NEW_BUILD_ID,
        system,
    )
}

/// A validated backup locator for the injected exchange, naming the same
/// staging tree the evidence does.
fn backup(staging: &Path) -> BackupLocator {
    BackupLocator::new(staging, staging.join(install::APP_BUNDLE_NAME))
        .expect("fixture backup locator")
}

fn exchange_failure(kind: SwapFailureKind, state: SwapState) -> install::InstallError {
    install::InstallError::Exchange {
        failure: SwapFailure {
            kind,
            state,
            observed: None,
        },
        staging: PathBuf::from("/private/fixture-staging"),
    }
}

fn no_revalidation() -> Result<(), Code> {
    Ok(())
}

// --------------------------------------------------------------------------
// Measurement
// --------------------------------------------------------------------------

#[test]
fn the_running_install_is_measured_from_the_canonical_installed_bundle() {
    let fixture = Fixture::new();

    let installed = fixture.installed();

    assert_eq!(installed.bundle(), fixture.app.as_path());
    assert_eq!(installed.identity().team_id(), bundle::TEAM_ID);
    assert_eq!(installed.identity().bundle_id(), BUNDLE_IDENTIFIER);
    assert_eq!(installed.identity().version(), OLD_VERSION);
    assert_eq!(
        installed.identity().build_id(),
        format!("{OLD_COMMIT}-{}", hex(&core_bytes()))
    );
    assert_eq!(installed.system_version(), Some(SYSTEM));
}

#[test]
fn a_bundle_outside_the_two_install_locations_is_never_measured() {
    let fixture = Fixture::new();
    let elsewhere = fixture.home.join("Downloads").join("Sluice.app");
    write_app(
        &elsewhere,
        OLD_VERSION,
        OLD_BUILD,
        OLD_COMMIT,
        &core_bytes(),
    );

    assert_eq!(
        measure_running_install_at(&elsewhere, &fixture.home, Some(SYSTEM), &runner()).err(),
        Some(ReplaceRefusal::RunningUnavailable)
    );
}

#[test]
fn an_unsigned_running_app_never_becomes_an_installable_identity() {
    let fixture = Fixture::new();
    let rejecting = FakeRunner {
        handler: RefCell::new(Box::new(|call| {
            assert_eq!(call.program, Path::new(CODESIGN));
            Ok(ToolOutput {
                success: false,
                stdout: Vec::new(),
            })
        })),
        calls: RefCell::new(Vec::new()),
    };

    let error = measure_running_install_at(&fixture.app, &fixture.home, Some(SYSTEM), &rejecting)
        .expect_err("an unverified App is not a running install");
    assert_eq!(error.code(), Code::SignatureInvalid);
    assert_eq!(rejecting.calls.borrow().len(), 1);
}

// --------------------------------------------------------------------------
// Fail-closed preconditions before any durable write
// --------------------------------------------------------------------------

#[test]
fn an_incompatible_system_stops_before_any_write() {
    let fixture = Fixture::new();
    let installed = fixture.installed_on(Some("25.9.9"));
    let callbacks = RefCell::new(Vec::new());

    let result = run_transaction(
        0_u8,
        &candidate("26.0"),
        &installed,
        OPERATION,
        &fixture.store(),
        backup(Path::new("/private/fixture-staging")),
        no_revalidation,
        |_, _| {
            callbacks.borrow_mut().push(());
            Ok(fixture.evidence(Path::new("/private/fixture-staging")))
        },
    );

    assert_eq!(result.err(), Some(ReplaceRefusal::Incompatible));
    assert_eq!(callbacks.borrow().len(), 0);
    assert_eq!(fixture.store().inspect().unwrap(), Inspect::None);
    assert!(!fixture.store_root.exists());
}

#[test]
fn an_unknown_system_version_stops_before_any_write() {
    let fixture = Fixture::new();
    let installed = fixture.installed_on(None);
    let callbacks = RefCell::new(Vec::new());

    let result = run_transaction(
        0_u8,
        &candidate("26.0"),
        &installed,
        OPERATION,
        &fixture.store(),
        backup(Path::new("/private/fixture-staging")),
        no_revalidation,
        |_, _| {
            callbacks.borrow_mut().push(());
            Ok(fixture.evidence(Path::new("/private/fixture-staging")))
        },
    );

    assert_eq!(result.err(), Some(ReplaceRefusal::CompatibilityUnknown));
    assert_eq!(callbacks.borrow().len(), 0);
    assert!(!fixture.store_root.exists());
}

#[test]
fn a_release_that_is_not_a_strict_upgrade_stops_before_any_write() {
    let fixture = Fixture::new();
    let installed = fixture.installed();
    let callbacks = RefCell::new(Vec::new());
    let same = CandidateFacts::fixture(
        Version::stable(29),
        bundle::TEAM_ID,
        "0.1.29",
        NEW_BUILD_ID,
        "26.0",
    );

    let result = run_transaction(
        0_u8,
        &same,
        &installed,
        OPERATION,
        &fixture.store(),
        backup(Path::new("/private/fixture-staging")),
        no_revalidation,
        |_, _| {
            callbacks.borrow_mut().push(());
            Ok(fixture.evidence(Path::new("/private/fixture-staging")))
        },
    );

    assert_eq!(result.err(), Some(ReplaceRefusal::NotAnUpgrade));
    assert_eq!(callbacks.borrow().len(), 0);
    assert!(!fixture.store_root.exists());
}

#[test]
fn a_release_that_is_no_longer_the_latest_stops_before_any_write() {
    let fixture = Fixture::new();
    let installed = fixture.installed();
    let callbacks = RefCell::new(Vec::new());
    let mut revalidations = 0;

    let result = run_transaction(
        0_u8,
        &candidate("26.0"),
        &installed,
        OPERATION,
        &fixture.store(),
        backup(Path::new("/private/fixture-staging")),
        || {
            revalidations += 1;
            Err(Code::SourceChanged)
        },
        |_, _| {
            callbacks.borrow_mut().push(());
            Ok(fixture.evidence(Path::new("/private/fixture-staging")))
        },
    );

    assert_eq!(
        result.err(),
        Some(ReplaceRefusal::ReleaseNotCurrent(Code::SourceChanged))
    );
    assert_eq!(revalidations, 1, "the latest release is read once");
    assert_eq!(callbacks.borrow().len(), 0);
    assert!(!fixture.store_root.exists());
}

// --------------------------------------------------------------------------
// The durable barrier and the single exchange
// --------------------------------------------------------------------------

#[test]
fn the_pending_barrier_is_durable_before_the_exchange_and_replaced_after_it() {
    let fixture = Fixture::new();
    let installed = fixture.installed();
    let store = fixture.store();
    let staging = fixture.base.join("staging");
    let observed_phase = RefCell::new(None);
    let attempts = RefCell::new(0);

    let report = run_transaction(
        core_bytes(),
        &candidate("26.0"),
        &installed,
        OPERATION,
        &store,
        backup(&staging),
        no_revalidation,
        |_candidate, _expected| {
            *attempts.borrow_mut() += 1;
            // The barrier must already be durable when the swap starts.
            let raw = fs::read(fixture.store_root.join(RECORD_FILE)).unwrap();
            let record: serde_json::Value = serde_json::from_slice(&raw).unwrap();
            assert_eq!(
                record["old"]["gui_cdhash"],
                serde_json::json!(vec![0x11; 20])
            );
            assert_eq!(
                record["target"]["gui_cdhash"],
                serde_json::json!(vec![0x22; 20])
            );
            let phase = match store.inspect().unwrap() {
                Inspect::Present(record) => Some(record.phase()),
                other => panic!("expected a pending record, found {other:?}"),
            };
            *observed_phase.borrow_mut() = phase;
            Ok(fixture.evidence(&staging))
        },
    )
    .expect("the fixture exchange applies");

    assert_eq!(*attempts.borrow(), 1, "exactly one exchange attempt");
    assert_eq!(*observed_phase.borrow(), Some(Phase::ReplacePending));
    assert!(matches!(report.result(), ReplaceResult::Replaced));
    assert_eq!(report.intent().phase(), Phase::Replaced);
    assert_eq!(report.intent().operation_id(), OPERATION);
    assert!(report.outcome_recorded());
    assert_eq!(report.retained_staging(), Some(staging.as_path()));
    assert_eq!(report.backup(), &backup(&staging));
    // The durable record names the controller-derived path and signed
    // identities, not anything the caller supplied.
    assert_eq!(report.intent().install_path(), fixture.app.as_path());
    assert_eq!(
        report.intent().old().build_id(),
        installed.identity().build_id()
    );
    assert_eq!(report.intent().target().version(), NEW_VERSION);
}

#[test]
fn an_applied_rename_error_requires_recovery_and_keeps_the_backup() {
    let fixture = Fixture::new();
    let installed = fixture.installed();
    let store = fixture.store();
    let locator = backup(Path::new("/private/fixture-staging"));

    let report = run_transaction(
        0_u8,
        &candidate("26.0"),
        &installed,
        OPERATION,
        &store,
        locator.clone(),
        no_revalidation,
        |_, _| {
            Err(exchange_failure(
                SwapFailureKind::RenameFailed,
                SwapState::Applied,
            ))
        },
    )
    .expect("an install error after moving the names is reported for recovery");

    assert_eq!(report.intent().phase(), Phase::RecoveryRequired);
    assert!(report.outcome_recorded());
    assert!(!report.replacement_durable());
    assert_eq!(
        report.retained_staging(),
        Some(Path::new("/private/fixture-staging")),
        "an applied exchange always retains the staging tree"
    );
    assert_eq!(report.backup(), &locator);
    let owner = store.outstanding_replace().unwrap().unwrap();
    assert_eq!(owner.outcome(), OwnerOutcome::Uncertain);
    assert_eq!(owner.backup(), &locator);
    assert_eq!(
        record_restart_requested(&store, OPERATION, report.intent().revision()),
        Err(ReplaceRefusal::RecoveryRequired)
    );
}

#[test]
fn an_unsynced_exchange_is_recovery_and_never_authorizes_a_restart() {
    let fixture = Fixture::new();
    let installed = fixture.installed();
    let store = fixture.store();
    let attempts = RefCell::new(0);

    let report = run_transaction(
        0_u8,
        &candidate("26.0"),
        &installed,
        OPERATION,
        &store,
        backup(Path::new("/private/fixture-staging")),
        no_revalidation,
        |_, _| {
            *attempts.borrow_mut() += 1;
            // The two names exchanged but the parent sync that would make the
            // new names durable failed. A crash can still roll this back.
            Err(exchange_failure(
                SwapFailureKind::SyncFailed,
                SwapState::Applied,
            ))
        },
    )
    .expect("an unsynced exchange is recorded as recovery, not repeated");

    assert!(matches!(report.result(), ReplaceResult::Unsynced { .. }));
    assert_eq!(
        report.intent().phase(),
        Phase::RecoveryRequired,
        "a non-durable exchange is never a recorded replacement"
    );
    assert!(report.outcome_recorded());
    assert!(!report.replacement_durable());
    assert_eq!(*attempts.borrow(), 1);
    // The backup is preserved: the old App may be there and the swap may still
    // be undone by the next crash.
    assert_eq!(
        report.retained_staging(),
        Some(Path::new("/private/fixture-staging"))
    );
    assert_eq!(
        report.backup(),
        &backup(Path::new("/private/fixture-staging"))
    );
    // Recovery may never request a restart, and never re-runs the exchange.
    assert_eq!(
        record_restart_requested(&store, OPERATION, report.intent().revision()),
        Err(ReplaceRefusal::RecoveryRequired)
    );
    assert_eq!(*attempts.borrow(), 1, "no retry after an unsynced swap");
}

#[test]
fn an_uncertain_exchange_requires_recovery_and_never_removes_the_staging_tree() {
    let fixture = Fixture::new();
    let installed = fixture.installed();

    let report = run_transaction(
        0_u8,
        &candidate("26.0"),
        &installed,
        OPERATION,
        &fixture.store(),
        backup(Path::new("/private/fixture-staging")),
        no_revalidation,
        |_, _| {
            Err(exchange_failure(
                SwapFailureKind::ParentUnavailable,
                SwapState::Uncertain,
            ))
        },
    )
    .expect("an uncertain exchange is recorded, not repeated");

    assert!(matches!(report.result(), ReplaceResult::Uncertain { .. }));
    assert_eq!(report.intent().phase(), Phase::RecoveryRequired);
    assert!(report.outcome_recorded());
    assert_eq!(
        report.retained_staging(),
        Some(Path::new("/private/fixture-staging"))
    );
    assert_eq!(
        report.backup(),
        &backup(Path::new("/private/fixture-staging")),
        "the locator is durable before the syscall, so it is known even when \
         the outcome is not"
    );
    match fixture.store().inspect().unwrap() {
        Inspect::Present(record) => assert_eq!(record.phase(), Phase::RecoveryRequired),
        other => panic!("unexpected record {other:?}"),
    }
}

#[test]
fn a_proven_not_applied_exchange_keeps_the_barrier_and_runs_no_second_attempt() {
    let fixture = Fixture::new();
    let installed = fixture.installed();
    let store = fixture.store();
    let attempts = RefCell::new(0);

    let report = run_transaction(
        0_u8,
        &candidate("26.0"),
        &installed,
        OPERATION,
        &store,
        backup(Path::new("/private/fixture-staging")),
        no_revalidation,
        |_, _| {
            *attempts.borrow_mut() += 1;
            Err(exchange_failure(
                SwapFailureKind::EntryChanged,
                SwapState::NotApplied,
            ))
        },
    )
    .expect("a not-applied exchange is reported, not retried");

    assert!(matches!(report.result(), ReplaceResult::NotApplied { .. }));
    assert_eq!(*attempts.borrow(), 1);
    // No phase expresses "still pending", so the barrier stays in place and the
    // controller reports that the outcome was not recorded.
    assert_eq!(report.intent().phase(), Phase::ReplacePending);
    assert!(!report.outcome_recorded());
    assert_eq!(report.retained_staging(), None);
    assert_eq!(
        report.backup(),
        &backup(Path::new("/private/fixture-staging")),
        "a not-applied attempt still reserved its backup location"
    );

    // A second operation is refused by the durable barrier, not by memory.
    let again = run_transaction(
        0_u8,
        &candidate("26.0"),
        &installed,
        OTHER_OPERATION,
        &store,
        backup(Path::new("/private/fixture-staging")),
        no_revalidation,
        |_, _| {
            *attempts.borrow_mut() += 1;
            Ok(fixture.evidence(Path::new("/private/other-staging")))
        },
    );
    assert_eq!(again.err(), Some(ReplaceRefusal::RecoveryRequired));
    assert_eq!(*attempts.borrow(), 1, "no second exchange attempt");
}

#[test]
fn a_competing_writer_cannot_start_a_second_exchange() {
    let fixture = Fixture::new();
    let installed = fixture.installed();
    let store = fixture.store();
    let attempts = RefCell::new(0);
    let other_attempts = RefCell::new(0);

    let report = run_transaction(
        0_u8,
        &candidate("26.0"),
        &installed,
        OPERATION,
        &store,
        backup(Path::new("/private/fixture-staging")),
        no_revalidation,
        |_, _| {
            *attempts.borrow_mut() += 1;
            // While the first attempt owns the exchange, a competing caller
            // tries to start its own transaction. The durable owner guard and
            // the held lock must refuse it before any write or swap.
            let competing = run_transaction(
                0_u8,
                &candidate("26.0"),
                &installed,
                OTHER_OPERATION,
                &store,
                backup(Path::new("/private/other-staging")),
                no_revalidation,
                |_, _| {
                    *other_attempts.borrow_mut() += 1;
                    Ok(fixture.evidence(Path::new("/private/other-staging")))
                },
            );
            assert!(matches!(
                competing.err(),
                Some(ReplaceRefusal::OperationActive)
                    | Some(ReplaceRefusal::RecoveryRequired)
                    | Some(ReplaceRefusal::Intent(_))
            ));
            Ok(fixture.evidence(Path::new("/private/fixture-staging")))
        },
    )
    .expect("the owning exchange still completes");

    assert_eq!(*attempts.borrow(), 1);
    assert_eq!(
        *other_attempts.borrow(),
        0,
        "the competing writer never reached an exchange"
    );
    assert_eq!(report.intent().phase(), Phase::Replaced);
    assert_eq!(report.intent().operation_id(), OPERATION);
}

#[test]
fn a_crash_between_the_barrier_and_the_exchange_is_unknown_recovery_not_a_restart() {
    let fixture = Fixture::new();
    let installed = fixture.installed();
    let store = fixture.store();
    let staging = fixture.base.join("staging");
    let attempts = RefCell::new(0);

    // The exchange closure reserves the attempt and then unwinds, exactly like
    // a process that dies during the swap: the guard is dropped without
    // publishing, so only the barrier and the durable owner record remain.
    let crashed = std::panic::catch_unwind(std::panic::AssertUnwindSafe(|| {
        run_transaction(
            0_u8,
            &candidate("26.0"),
            &installed,
            OPERATION,
            &store,
            backup(&staging),
            no_revalidation,
            |_, _| {
                *attempts.borrow_mut() += 1;
                panic!("simulated crash during the exchange");
            },
        )
    }));
    assert!(crashed.is_err(), "the simulated crash unwinds");
    assert_eq!(*attempts.borrow(), 1);

    // The record is still the barrier, never a fabricated replacement.
    let pending = match store.inspect().unwrap() {
        Inspect::Present(record) => *record,
        other => panic!("unexpected record {other:?}"),
    };
    assert_eq!(pending.phase(), Phase::ReplacePending);

    // A later process reads the durable owner record: unknown outcome plus the
    // backup locator, never a restart.
    let owner = store
        .outstanding_replace()
        .expect("the owner record is durable")
        .expect("the crashed attempt reserved its backup");
    assert_eq!(owner.operation_id(), OPERATION);
    assert_eq!(owner.outcome(), OwnerOutcome::Pending);

    // No new operation and no restart may proceed over the unknown attempt.
    let blocked = run_transaction(
        0_u8,
        &candidate("26.0"),
        &installed,
        OTHER_OPERATION,
        &store,
        backup(&fixture.base.join("other-staging")),
        no_revalidation,
        |_, _| {
            *attempts.borrow_mut() += 1;
            Ok(fixture.evidence(&fixture.base.join("other-staging")))
        },
    );
    assert_eq!(blocked.err(), Some(ReplaceRefusal::RecoveryRequired));
    assert_eq!(*attempts.borrow(), 1, "no retry after the crash");
}

#[test]
fn a_disk_bundle_at_the_install_path_is_never_restart_evidence() {
    let fixture = Fixture::new();
    let installed = fixture.installed();
    let store = fixture.store();
    let staging = fixture.base.join("staging");

    // A recorded replacement whose backup still exists, and a verified bundle
    // now at the install path. Neither is proof of which image executes: the
    // old process may still run from the moved-aside tree while the path holds
    // the candidate, or the reverse.
    let report = run_transaction(
        0_u8,
        &candidate("26.0"),
        &installed,
        OPERATION,
        &store,
        backup(&staging),
        no_revalidation,
        |_, _| Ok(fixture.evidence(&staging)),
    )
    .expect("the fixture exchange applies");
    assert_eq!(report.intent().phase(), Phase::Replaced);
    assert_eq!(
        record_restart_requested(&store, OPERATION, report.intent().revision())
            .expect("a durable replacement may request a restart")
            .phase(),
        Phase::RestartRequested
    );

    // The install path now measures as B, but the process still executes A.
    fs::remove_dir_all(&fixture.app).unwrap();
    write_app(&fixture.app, NEW_VERSION, "50", OLD_COMMIT, &core_bytes());
    let measured_b = measure_running_install_at(
        &fixture.app,
        &fixture.home,
        Some(SYSTEM),
        &runner_for_release(NEW_VERSION, "50"),
    )
    .unwrap();
    assert_eq!(measured_b.identity().version(), NEW_VERSION);
    let before = fs::read(fixture.store_root.join(RECORD_FILE)).unwrap();
    use intent::ReconcileOutcome::*;
    for (exe, cdhash, outcome) in [
        (
            fixture.app.join(bundle::GUI_PATH),
            [0x11; 20],
            OldStillRunning,
        ),
        (
            fixture.app.join(bundle::GUI_PATH),
            [0x33; 20],
            UnexpectedBuild,
        ),
        (
            fixture.app.join(bundle::CORE_PATH),
            [0x22; 20],
            WrongInstallPath,
        ),
        (
            fixture.app.join("Contents/./MacOS/sluice-gui"),
            [0x22; 20],
            WrongInstallPath,
        ),
        (
            staging.join("Sluice.app").join(bundle::GUI_PATH),
            [0x22; 20],
            WrongInstallPath,
        ),
    ] {
        assert_eq!(
            transaction::reconcile_running_fixture(&store, exe, Some(cdhash)).unwrap(),
            outcome
        );
        assert_eq!(
            fs::read(fixture.store_root.join(RECORD_FILE)).unwrap(),
            before
        );
    }
    let exe = fixture.app.join(bundle::GUI_PATH);
    assert_eq!(
        transaction::reconcile_running_fixture(&store, &exe, None).unwrap(),
        UnexpectedBuild
    );
    assert_eq!(
        transaction::reconcile_running_fixture(&store, &exe, Some([0x22; 20])).unwrap(),
        Activated
    );
    assert_eq!(
        transaction::reconcile_running_fixture(&store, &exe, Some([0x22; 20])).unwrap(),
        AlreadyActivated
    );
}

#[test]
fn a_recorded_replacement_refuses_a_second_operation() {
    let fixture = Fixture::new();
    let installed = fixture.installed();
    let store = fixture.store();
    let attempts = RefCell::new(0);

    run_transaction(
        0_u8,
        &candidate("26.0"),
        &installed,
        OPERATION,
        &store,
        backup(Path::new("/private/fixture-staging")),
        no_revalidation,
        |_, _| {
            *attempts.borrow_mut() += 1;
            Ok(fixture.evidence(Path::new("/private/fixture-staging")))
        },
    )
    .expect("the fixture exchange applies");

    let again = run_transaction(
        0_u8,
        &candidate("26.0"),
        &installed,
        OTHER_OPERATION,
        &store,
        backup(Path::new("/private/fixture-staging")),
        no_revalidation,
        |_, _| {
            *attempts.borrow_mut() += 1;
            Ok(fixture.evidence(Path::new("/private/other-staging")))
        },
    );
    assert_eq!(again.err(), Some(ReplaceRefusal::OperationActive));
    assert_eq!(*attempts.borrow(), 1, "no second exchange attempt");
}

#[test]
fn a_failed_outcome_write_is_reported_without_repeating_the_exchange() {
    let fixture = Fixture::new();
    let installed = fixture.installed();
    let store = fixture.store();
    let staging = fixture.base.join("staging");
    let attempts = RefCell::new(0);

    let report = run_transaction(
        0_u8,
        &candidate("26.0"),
        &installed,
        OPERATION,
        &store,
        backup(&staging),
        no_revalidation,
        |_, _| {
            *attempts.borrow_mut() += 1;
            // Make the state directory unwritable for the outcome write only.
            fs::set_permissions(&fixture.store_root, Permissions::from_mode(0o500))
                .expect("restrict the state directory");
            Ok(fixture.evidence(&staging))
        },
    )
    .expect("the exchange itself succeeded");

    let restore = PermissionsGuard::new(&fixture.store_root);
    assert_eq!(*attempts.borrow(), 1);
    assert!(matches!(report.result(), ReplaceResult::Replaced));
    assert!(
        !report.outcome_recorded(),
        "a failed outcome write must be visible"
    );
    assert_eq!(report.intent().phase(), Phase::ReplacePending);
    assert!(!report.replacement_durable());
    // The exchange applied, so the backup is retained even though the record
    // could not be advanced.
    assert_eq!(report.retained_staging(), Some(staging.as_path()));
    drop(restore);
}

#[test]
fn a_corrupt_record_requires_recovery_and_is_never_overwritten() {
    let fixture = Fixture::new();
    let installed = fixture.installed();
    let store = fixture.store();
    // Create the private directory and a damaged record the way a crashed or
    // tampered writer would.
    store
        .confirm(intent::ConfirmRequest::new(
            None,
            OPERATION,
            fixture.app.clone(),
            installed
                .identity()
                .clone()
                .with_gui_cdhash(intent::GuiCdHash::from_bytes([0x11; 20]).unwrap()),
            intent::AppIdentity::new(
                bundle::TEAM_ID,
                BUNDLE_IDENTIFIER,
                NEW_VERSION,
                NEW_BUILD_ID,
            )
            .unwrap()
            .with_gui_cdhash(intent::GuiCdHash::from_bytes([0x22; 20]).unwrap()),
        ))
        .expect("fixture record");
    let record = fixture.store_root.join(RECORD_FILE);
    fs::write(&record, b"{not a record").expect("damage the record");
    fs::set_permissions(&record, Permissions::from_mode(0o600)).expect("record mode");
    let before = fs::read(&record).unwrap();
    let attempts = RefCell::new(0);

    let result = run_transaction(
        0_u8,
        &candidate("26.0"),
        &installed,
        OTHER_OPERATION,
        &store,
        backup(Path::new("/private/fixture-staging")),
        no_revalidation,
        |_, _| {
            *attempts.borrow_mut() += 1;
            Ok(fixture.evidence(Path::new("/private/fixture-staging")))
        },
    );

    assert_eq!(result.err(), Some(ReplaceRefusal::RecoveryRequired));
    assert_eq!(*attempts.borrow(), 0);
    assert_eq!(fs::read(&record).unwrap(), before, "never rewritten");
}

// --------------------------------------------------------------------------
// Only a recorded replacement may request a restart
// --------------------------------------------------------------------------

#[test]
fn a_restart_request_requires_a_recorded_replacement_at_the_read_revision() {
    let fixture = Fixture::new();
    let installed = fixture.installed();
    let store = fixture.store();

    // Nothing confirmed yet: there is no operation to restart.
    assert_eq!(
        record_restart_requested(&store, OPERATION, 1),
        Err(ReplaceRefusal::OperationConflict)
    );

    let pending = run_transaction(
        0_u8,
        &candidate("26.0"),
        &installed,
        OPERATION,
        &store,
        backup(Path::new("/private/fixture-staging")),
        no_revalidation,
        |_, _| {
            Err(exchange_failure(
                SwapFailureKind::EntryChanged,
                SwapState::NotApplied,
            ))
        },
    )
    .expect("the not-applied exchange is reported");
    assert_eq!(pending.intent().phase(), Phase::ReplacePending);
    assert_eq!(
        record_restart_requested(&store, OPERATION, pending.intent().revision()),
        Err(ReplaceRefusal::OperationConflict),
        "a pending barrier proves no replacement"
    );
    // The same barrier also refuses a second operation of any kind.
    let blocked = run_transaction(
        0_u8,
        &candidate("26.0"),
        &installed,
        OTHER_OPERATION,
        &store,
        backup(Path::new("/private/fixture-staging")),
        no_revalidation,
        |_, _| panic!("no exchange may run over an active barrier"),
    );
    assert_eq!(blocked.err(), Some(ReplaceRefusal::RecoveryRequired));
}

#[test]
fn only_a_replaced_record_at_its_own_revision_grants_a_restart_request() {
    let fixture = Fixture::new();
    let installed = fixture.installed();
    let store = fixture.store();

    let report = run_transaction(
        0_u8,
        &candidate("26.0"),
        &installed,
        OPERATION,
        &store,
        backup(Path::new("/private/fixture-staging")),
        no_revalidation,
        |_, _| Ok(fixture.evidence(Path::new("/private/fixture-staging"))),
    )
    .expect("the applied exchange is recorded");
    assert_eq!(report.intent().phase(), Phase::Replaced);
    let revision = report.intent().revision();

    assert_eq!(
        record_restart_requested(&store, OTHER_OPERATION, revision),
        Err(ReplaceRefusal::OperationConflict),
        "a restart request names its own operation"
    );
    assert_eq!(
        record_restart_requested(&store, OPERATION, revision + 1),
        Err(ReplaceRefusal::OperationConflict),
        "a stale or invented revision is refused"
    );
    let requested = record_restart_requested(&store, OPERATION, revision)
        .expect("a recorded replacement may request a restart");
    assert_eq!(requested.phase(), Phase::RestartRequested);
    assert_eq!(requested.operation_id(), OPERATION);
    assert_eq!(
        record_restart_requested(&store, OPERATION, requested.revision()),
        Err(ReplaceRefusal::OperationConflict),
        "the request is recorded once"
    );
    // Requesting a restart is a durable record, not a launch: nothing else
    // happened to the record.
    assert_eq!(requested.install_path(), fixture.app.as_path());
}

#[test]
fn an_uncertain_outcome_may_never_request_a_restart() {
    let fixture = Fixture::new();
    let installed = fixture.installed();
    let store = fixture.store();

    let report = run_transaction(
        0_u8,
        &candidate("26.0"),
        &installed,
        OPERATION,
        &store,
        backup(Path::new("/private/fixture-staging")),
        no_revalidation,
        |_, _| {
            Err(exchange_failure(
                SwapFailureKind::ParentUnavailable,
                SwapState::Uncertain,
            ))
        },
    )
    .expect("the uncertain exchange is recorded");

    assert_eq!(
        record_restart_requested(&store, OPERATION, report.intent().revision()),
        Err(ReplaceRefusal::RecoveryRequired)
    );
}

// --------------------------------------------------------------------------
// Helpers
// --------------------------------------------------------------------------

/// Restores the state directory's mode so the temporary root can be removed,
/// even if an assertion fails first.
struct PermissionsGuard(PathBuf);

impl PermissionsGuard {
    fn new(path: &Path) -> Self {
        Self(path.to_path_buf())
    }
}

impl Drop for PermissionsGuard {
    fn drop(&mut self) {
        let _ = fs::set_permissions(&self.0, Permissions::from_mode(0o700));
    }
}
