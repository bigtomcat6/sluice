#![cfg(target_os = "macos")]

//! Offline fixture tests for the private staged-App bundle verifier.
//!
//! Every bundle lives under its own temporary root; no real signed App,
//! `/Applications`, user state or network is touched. Native verification
//! commands (`codesign`, `syspolicy_check`, `plutil`) are replaced by a
//! deterministic in-memory runner, so these tests prove the fail-closed
//! contract without signing or notarizing anything.
//!
//! The typed `Info.plist` values, arm64 Mach-O headers and sealed JSON
//! resources are synthetic fixtures shaped exactly like the released bundle.
//! A small number of cases intentionally invoke the real stock tools through
//! `SystemRunner` to prove argv handling and the fail-closed path when the
//! staged fixture is unsigned; those probes are read-only.

#[path = "../src/error.rs"]
mod error;
#[path = "../src/manager/hash.rs"]
#[allow(dead_code)]
pub(crate) mod hash;
mod manager {
    pub(crate) use crate::hash;
}
#[path = "../src/update/bundle.rs"]
mod bundle;

use base64::{engine::general_purpose::STANDARD, Engine};
use bundle::{
    BoundBundle, BundleError, ExpectedBundle, ExpectedInstalled, Runner, SystemRunner, ToolOutput,
    BUNDLE_IDENTIFIER, CODESIGN, CODE_REQUIREMENT, CORE_EXECUTABLE, CORE_PATH, GUI_EXECUTABLE,
    GUI_PATH, LEGACY_CORE_EXECUTABLE, LEGACY_CORE_PATH, MINIMUM_SYSTEM_VERSION, PLUTIL,
    SYSPOLICY_CHECK, TEAM_ID,
};
use error::Code;
use std::{
    cell::RefCell,
    collections::VecDeque,
    ffi::{OsStr, OsString},
    fs::{self, Permissions},
    os::unix::fs::{symlink, MetadataExt, PermissionsExt},
    path::{Path, PathBuf},
    time::Duration,
};
use tempfile::TempDir;

const VERSION: &str = "0.1.30";
const COMMIT: &str = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa";
const OTHER_COMMIT: &str = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb";
const BUILD: &str = "50";
const CORE_CODE: &str = "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc";
const GUI_CODE: &str = "dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd";
const OTHER_SHA: &str = "9999999999999999999999999999999999999999999999999999999999999999";

/// One recorded invocation, used both to answer the request and to assert the
/// exact argv the production code produces.
#[derive(Clone, Debug)]
struct Call {
    program: PathBuf,
    args: Vec<OsString>,
    stdin: Option<Vec<u8>>,
}

type Handler = Box<dyn FnMut(&Call) -> Result<ToolOutput, BundleError>>;

struct FakeRunner {
    handler: RefCell<Handler>,
    pub calls: RefCell<Vec<Call>>,
}

impl FakeRunner {
    fn new(handler: Handler) -> Self {
        Self {
            handler: RefCell::new(handler),
            calls: RefCell::new(Vec::new()),
        }
    }

    fn plutil_inputs(&self) -> Vec<Vec<u8>> {
        self.calls
            .borrow()
            .iter()
            .filter(|call| call.program == Path::new(PLUTIL))
            .filter_map(|call| call.stdin.clone())
            .collect()
    }
}

impl Runner for FakeRunner {
    fn run(
        &self,
        program: &Path,
        args: &[OsString],
        stdin: Option<&[u8]>,
        _timeout: Duration,
        _max_output: usize,
    ) -> Result<ToolOutput, BundleError> {
        let call = Call {
            program: program.to_path_buf(),
            args: args.to_vec(),
            stdin: stdin.map(|bytes| bytes.to_vec()),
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

fn failed(stdout: &[u8]) -> ToolOutput {
    ToolOutput {
        success: false,
        stdout: stdout.to_vec(),
    }
}

fn tool_error() -> Result<ToolOutput, BundleError> {
    Err(BundleError::new(
        Code::Unsupported,
        "required macOS verification tool is unavailable",
    ))
}

/// Answers by program name. `plutil` extracts a synthetic string value for
/// the requested key, so the fixture plist bytes never need a real parser.
fn standard_runner(values: Vec<(&'static str, &'static str)>) -> FakeRunner {
    let mut queue: VecDeque<(&'static str, &'static str)> = values.into_iter().collect();
    FakeRunner::new(Box::new(move |call| {
        match call.program.to_str().unwrap_or("") {
            CODESIGN => Ok(ok(b"")),
            SYSPOLICY_CHECK => Ok(ok(br#"{"output": []}"#)),
            PLUTIL => {
                let key = call
                    .args
                    .get(1)
                    .and_then(|value| value.to_str())
                    .unwrap_or("");
                let found = queue
                    .iter()
                    .position(|(candidate, _)| *candidate == key)
                    .and_then(|index| queue.remove(index))
                    .ok_or_else(|| {
                        BundleError::new(Code::BundleMismatch, "Info.plist value is missing")
                    })?;
                Ok(ok(found.1.as_bytes()))
            }
            _ => tool_error(),
        }
    }))
}

fn default_values() -> Vec<(&'static str, &'static str)> {
    vec![
        ("CFBundleIdentifier", BUNDLE_IDENTIFIER),
        ("CFBundleExecutable", GUI_EXECUTABLE),
        ("CFBundlePackageType", "APPL"),
        ("CFBundleShortVersionString", "0.1.30"),
        ("CFBundleVersion", BUILD),
        ("LSMinimumSystemVersion", MINIMUM_SYSTEM_VERSION),
    ]
}

/// A minimal thin arm64 Mach-O with `LC_BUILD_VERSION` for macOS.
fn macho() -> Vec<u8> {
    let mut raw = Vec::new();
    raw.extend(0xfeedfacf_u32.to_le_bytes());
    raw.extend(0x0100000c_u32.to_le_bytes());
    raw.extend(0_u32.to_le_bytes());
    raw.extend(2_u32.to_le_bytes()); // MH_EXECUTE
    raw.extend(1_u32.to_le_bytes()); // ncmds
    raw.extend(24_u32.to_le_bytes()); // sizeofcmds
    raw.extend(0_u32.to_le_bytes());
    raw.extend(0_u32.to_le_bytes());
    raw.extend(0x32_u32.to_le_bytes()); // LC_BUILD_VERSION
    raw.extend(24_u32.to_le_bytes());
    raw.extend(1_u32.to_le_bytes()); // platform macOS
    raw.extend((26_u32 << 16).to_le_bytes());
    raw.extend((26_u32 << 16).to_le_bytes());
    raw.extend(0_u32.to_le_bytes());
    raw
}

fn xml_plist() -> String {
    let mut keys = String::new();
    for (key, value) in default_values() {
        keys.push_str(&format!("<key>{key}</key><string>{value}</string>"));
    }
    format!(
        "<?xml version=\"1.0\" encoding=\"UTF-8\"?>\n<plist version=\"1.0\"><dict>{keys}</dict></plist>\n"
    )
}

fn binary_plist() -> Vec<u8> {
    // `plutil` in this harness parses by key, so the header is what proves a
    // binary property list is recognized rather than routed as XML.
    let mut raw = b"bplist00".to_vec();
    raw.extend(b"\x00\x01\x02");
    raw
}

fn release_build(version: &str, commit: &str, core: &str, gui: &str) -> String {
    release_build_named(CORE_EXECUTABLE, version, commit, core, gui)
}

/// A sealed build whose one Core key is the given name, so a legacy or
/// mismatched combination can be shaped explicitly.
fn release_build_named(
    core_name: &str,
    version: &str,
    commit: &str,
    core: &str,
    gui: &str,
) -> String {
    format!(
        r#"{{"version":"{version}","commit":"{commit}","binary_digest_kind":"unsigned_macho_sha256","verification":{{"status":"not_run","scope":"external","commit":"{commit}","source_clean":true,"gates":[]}},"binaries":{{"{core_name}":"{core}","sluice-gui":"{gui}"}},"toolchains":{{}}}}"#
    )
}

fn core_contract(version: &str, commit: &str, code: &str) -> String {
    let ledger = "f".repeat(64);
    format!(
        r#"{{"schema_version":1,"version":"{version}","commit":"{commit}","code_sha256":"{code}",
"os":"darwin","arch":"arm64","min_system":"26.0","manager_ipc":{{"major":1,"minor":0}},
"capabilities":["idle_stop","activate","force_stop","manager_owned_custom_v1",
"manager_handoff_claim_v1","manager_operation_result_v1"],
"control_contract":{{"snapshot":"snapshot-v3-configured-v1","configuration":"configuration-v3-v1"}},
"formats":{{"config_toml":"toml-v4","credentials":"env-v1",
"migration_ledger_sha256":"{ledger}","router_json":"router-json-v7+system-one-v1",
"session_binding":"configured-session-bindings-v1"}},
"pairing":{{"source_build_id":"","evidence":""}}}}"#
    )
}

struct Fixture {
    _root: TempDir,
    app: PathBuf,
    core_sha256: String,
}

impl Fixture {
    fn new() -> Self {
        Self::with_parent("stage", 0o700)
    }

    /// The same synthetic signed bundle at the canonical installed name under
    /// an `Applications` parent, which is readable and searchable by
    /// group/other like the real install directory.
    fn installed() -> Self {
        Self::with_parent("Applications", 0o755)
    }

    fn with_parent(parent_name: &str, parent_mode: u32) -> Self {
        let root = tempfile::tempdir().unwrap();
        let base = fs::canonicalize(root.path()).unwrap();
        fs::set_permissions(&base, Permissions::from_mode(0o700)).unwrap();
        let parent = base.join(parent_name);
        fs::create_dir(&parent).unwrap();
        fs::set_permissions(&parent, Permissions::from_mode(parent_mode)).unwrap();
        let app = parent.join("Sluice.app");
        fs::create_dir(&app).unwrap();
        fs::set_permissions(&app, Permissions::from_mode(0o755)).unwrap();
        for relative in ["Contents", "Contents/MacOS", "Contents/Resources"] {
            let path = app.join(relative);
            fs::create_dir(&path).unwrap();
            fs::set_permissions(&path, Permissions::from_mode(0o755)).unwrap();
        }
        let mut fixture = Self {
            _root: root,
            app,
            core_sha256: String::new(),
        };
        fixture.write_plist(&xml_plist());
        fixture.write_executable(GUI_PATH, &macho());
        fixture.write_executable(CORE_PATH, &macho());
        fixture.write_resource(
            "Contents/Resources/release-build.json",
            release_build(VERSION, COMMIT, CORE_CODE, GUI_CODE).as_bytes(),
        );
        fixture.write_resource(
            "Contents/Resources/core-runtime-contract.json",
            core_contract(VERSION, COMMIT, CORE_CODE).as_bytes(),
        );
        fixture.core_sha256 = crate::hash::sha256_reader(macho().as_slice()).unwrap();
        fixture
    }

    fn write_plist(&self, contents: &str) {
        self.write_resource("Contents/Info.plist", contents.as_bytes());
    }

    fn write_raw_plist(&self, contents: &[u8]) {
        self.write_resource("Contents/Info.plist", contents);
    }

    fn write_resource(&self, relative: &str, contents: &[u8]) {
        let path = self.app.join(relative);
        fs::write(&path, contents).unwrap();
        fs::set_permissions(&path, Permissions::from_mode(0o644)).unwrap();
    }

    fn write_executable(&self, relative: &str, contents: &[u8]) {
        let path = self.app.join(relative);
        fs::write(&path, contents).unwrap();
        fs::set_permissions(&path, Permissions::from_mode(0o755)).unwrap();
    }

    fn rewrite_core(&self, contents: &[u8]) -> String {
        self.write_executable(CORE_PATH, contents);
        crate::hash::sha256_reader(contents).unwrap()
    }

    /// Rewrite the fixture's sealed release build so it names the given Core.
    fn seal_core_name(&self, core_name: &str) {
        self.write_resource(
            "Contents/Resources/release-build.json",
            release_build_named(core_name, VERSION, COMMIT, CORE_CODE, GUI_CODE).as_bytes(),
        );
    }

    /// Move the fixture's Core to the pre-rename name and seal that name.
    fn use_legacy_core(&self) {
        fs::rename(self.app.join(CORE_PATH), self.app.join(LEGACY_CORE_PATH)).unwrap();
        self.seal_core_name(LEGACY_CORE_EXECUTABLE);
    }

    fn remove(&self, relative: &str) {
        fs::remove_file(self.app.join(relative)).unwrap();
    }
}

fn inspect(fixture: &Fixture, runner: &FakeRunner) -> Result<BoundBundle, BundleError> {
    bundle::inspect_staged_app_with_runner(&fixture.app, runner)
}

fn verify(
    fixture: &Fixture,
    runner: &FakeRunner,
    expected: &ExpectedBundle<'_>,
) -> Result<bundle::VerifiedApp, BundleError> {
    bundle::verify_staged_app_with_runner(&fixture.app, expected, runner)
}

fn expectation() -> ExpectedBundle<'static> {
    ExpectedBundle::new(VERSION, COMMIT, TEAM_ID).expect("fixture expectation")
}

#[test]
fn authentic_staged_app_binds_every_field_from_the_signed_bundle() {
    let fixture = Fixture::new();
    let runner = standard_runner(default_values());
    let bound = inspect(&fixture, &runner).expect("fixture bundle is authentic");

    assert_eq!(bound.version(), VERSION);
    assert_eq!(bound.marketing_version(), VERSION);
    assert_eq!(bound.commit(), COMMIT);
    assert_eq!(bound.bundle_build(), BUILD);
    assert_eq!(bound.team_id(), TEAM_ID);
    assert_eq!(bound.core().version(), VERSION);
    assert_eq!(bound.core().commit(), COMMIT);
    assert_eq!(bound.core().code_sha256(), CORE_CODE);
    assert_eq!(bound.core().binary_sha256(), fixture.core_sha256);
    assert_eq!(
        bound.core().build_id(),
        format!("{COMMIT}-{}", fixture.core_sha256)
    );
    assert_eq!(bound.core().minimum_system(), MINIMUM_SYSTEM_VERSION);
    assert_eq!(bound.core().architecture(), "arm64");
    assert_eq!(bound.marketing_version(), "0.1.30");

    // The signed Core bytes digest is measured, not read from any manifest.
    assert_ne!(bound.core().binary_sha256(), CORE_CODE);
}

#[test]
fn xml_and_binary_info_plists_are_both_accepted() {
    for raw in [xml_plist().as_bytes().to_vec(), binary_plist()] {
        let fixture = Fixture::new();
        fixture.write_raw_plist(&raw);
        let runner = standard_runner(default_values());
        let bound = inspect(&fixture, &runner).expect("both plist encodings are valid");
        assert_eq!(bound.version(), VERSION);
    }
}

#[test]
fn info_plist_must_be_a_real_property_list() {
    let fixture = Fixture::new();
    fixture.write_raw_plist(b"not a plist at all");
    let runner = standard_runner(default_values());
    let error = inspect(&fixture, &runner).expect_err("text is not a property list");
    assert_eq!(error.code(), Code::BundleMismatch);
    assert!(
        runner.plutil_inputs().is_empty(),
        "plutil is not asked to parse non-plist bytes"
    );
}

#[test]
fn each_pinned_info_plist_value_rejects_a_different_value() {
    let cases: Vec<(&str, &str)> = vec![
        ("CFBundleIdentifier", "com.example.evil"),
        ("CFBundleExecutable", "Gateway"),
        ("CFBundlePackageType", "FMWK"),
        ("CFBundleShortVersionString", "0.2.0"),
        ("LSMinimumSystemVersion", "14.0"),
    ];
    for (key, replacement) in cases {
        let fixture = Fixture::new();
        let mut values = default_values();
        for entry in values.iter_mut() {
            if entry.0 == key {
                entry.1 = replacement;
            }
        }
        let runner = standard_runner(values);
        let error = inspect(&fixture, &runner).expect_err("a different pinned value must fail");
        assert_eq!(error.code(), Code::BundleMismatch, "{key}");
    }
}

#[test]
fn bundle_build_number_must_be_a_positive_integer() {
    for invalid in ["0", "", "01", "1234567890", "5a", " 5"] {
        let fixture = Fixture::new();
        let mut values = default_values();
        for entry in values.iter_mut() {
            if entry.0 == "CFBundleVersion" {
                entry.1 = invalid;
            }
        }
        let runner = standard_runner(values);
        assert!(
            inspect(&fixture, &runner).is_err(),
            "bundle build {invalid:?} must be refused"
        );
    }
}

#[test]
fn missing_or_non_string_plist_values_fail_closed() {
    let fixture = Fixture::new();
    let runner = standard_runner(vec![("CFBundleIdentifier", BUNDLE_IDENTIFIER)]);
    let error = inspect(&fixture, &runner).expect_err("missing keys are refused");
    assert_eq!(error.code(), Code::BundleMismatch);

    let fixture = Fixture::new();
    let runner = FakeRunner::new(Box::new(|call| {
        if call.program == Path::new(PLUTIL) {
            // `plutil -expect string` fails for an integer-valued key.
            Ok(failed(b""))
        } else if call.program == Path::new(SYSPOLICY_CHECK) {
            Ok(ok(br#"{"output": []}"#))
        } else {
            Ok(ok(b""))
        }
    }));
    let error = inspect(&fixture, &runner).expect_err("non-string values are refused");
    assert_eq!(error.code(), Code::BundleMismatch);
}

#[test]
fn codesign_is_invoked_with_the_inline_apple_requirement() {
    let fixture = Fixture::new();
    let runner = standard_runner(default_values());
    inspect(&fixture, &runner).expect("fixture bundle is authentic");

    let calls = runner.calls.borrow();
    let call = calls
        .iter()
        .find(|call| call.program == Path::new(CODESIGN))
        .expect("codesign was invoked");
    assert_eq!(
        call.args,
        vec![
            OsString::from("--verify"),
            OsString::from("--strict"),
            OsString::from("--deep"),
            OsString::from(format!("-R={CODE_REQUIREMENT}")),
            OsString::from("--"),
            fixture.app.as_os_str().to_owned(),
        ]
    );
    assert!(CODE_REQUIREMENT.contains("identifier \"local.sluice.gui\""));
    assert!(CODE_REQUIREMENT.contains("anchor apple generic"));
    assert!(CODE_REQUIREMENT.contains("certificate 1[field.1.2.840.113635.100.6.2.6]"));
    assert!(CODE_REQUIREMENT.contains("certificate leaf[field.1.2.840.113635.100.6.1.13]"));
    assert!(CODE_REQUIREMENT.contains("certificate leaf[subject.OU] = XD63JV858G"));
}

#[test]
fn plutil_receives_the_exact_sealed_plist_bytes() {
    let fixture = Fixture::new();
    let runner = standard_runner(default_values());
    inspect(&fixture, &runner).expect("fixture bundle is authentic");
    let sealed = fs::read(fixture.app.join("Contents/Info.plist")).unwrap();
    let inputs = runner.plutil_inputs();
    assert_eq!(inputs.len(), 6, "one typed extraction per pinned key");
    assert!(inputs.iter().all(|input| *input == sealed));

    let fixture = Fixture::new();
    fixture.write_raw_plist(&binary_plist());
    let runner = standard_runner(default_values());
    inspect(&fixture, &runner).expect("binary plist is authentic");
    let sealed = fs::read(fixture.app.join("Contents/Info.plist")).unwrap();
    assert!(runner.plutil_inputs().iter().all(|input| *input == sealed));
}

#[test]
fn syspolicy_distribution_is_invoked_with_json_and_bounds_failures() {
    let fixture = Fixture::new();
    let runner = standard_runner(default_values());
    inspect(&fixture, &runner).expect("fixture bundle is authentic");
    let call = runner
        .calls
        .borrow()
        .iter()
        .find(|call| call.program == Path::new(SYSPOLICY_CHECK))
        .cloned()
        .expect("syspolicy_check was invoked");
    assert_eq!(
        call.args,
        vec![
            OsString::from("distribution"),
            OsString::from("--json"),
            OsString::from("--"),
            fixture.app.as_os_str().to_owned(),
        ]
    );

    for output in [
        failed(br#"{"output": []}"#),
        ok(br#"{"output": [{"SyspolicyCheckShortError": "Notary Ticket Missing"}]}"#),
        ok(b"not json"),
        ok(br#"{}"#),
        ok(br#"{"output": []} trailing"#),
    ] {
        let fixture = Fixture::new();
        let runner = FakeRunner::new(Box::new(move |call| {
            if call.program == Path::new(SYSPOLICY_CHECK) {
                Ok(output.clone())
            } else {
                Ok(ok(b""))
            }
        }));
        let error = inspect(&fixture, &runner).expect_err("distribution failure is refused");
        assert_eq!(error.code(), Code::BundleMismatch);
    }
}

#[test]
fn signature_or_distribution_rejection_never_reads_the_bundle() {
    for program in [CODESIGN, SYSPOLICY_CHECK] {
        let fixture = Fixture::new();
        let runner = FakeRunner::new(Box::new(move |call| {
            if call.program == Path::new(program) {
                Ok(failed(b""))
            } else {
                Ok(ok(b""))
            }
        }));
        let error = inspect(&fixture, &runner).expect_err("rejection is fatal");
        let expected = if program == CODESIGN {
            Code::SignatureInvalid
        } else {
            Code::BundleMismatch
        };
        assert_eq!(error.code(), expected);
        assert_eq!(
            runner.calls.borrow().len(),
            if program == CODESIGN { 1 } else { 2 },
            "no plist or binary work happens after rejection"
        );
    }
}

#[test]
fn missing_tool_and_spawn_failure_are_fixed_errors() {
    let fixture = Fixture::new();
    let runner = FakeRunner::new(Box::new(|_| tool_error()));
    let error = inspect(&fixture, &runner).expect_err("missing tool fails closed");
    assert_eq!(error.code(), Code::Unsupported);
    assert_eq!(
        error.detail(),
        "required macOS verification tool is unavailable"
    );

    let fixture = Fixture::new();
    let runner = FakeRunner::new(Box::new(|_| {
        Err(BundleError::new(
            Code::Timeout,
            "macOS verification tool timed out",
        ))
    }));
    let error = inspect(&fixture, &runner).expect_err("timeout fails closed");
    assert_eq!(error.code(), Code::Timeout);
}

#[test]
fn non_arm64_or_non_macho_executables_are_refused() {
    let cases = vec![
        Vec::<u8>::new(),
        b"#!/bin/sh\nexit 0\n".to_vec(),
        {
            // x86_64 thin Mach-O
            let mut raw = macho();
            raw[4..8].copy_from_slice(&0x01000007_u32.to_le_bytes());
            raw
        },
        {
            // universal/fat header
            let mut raw = vec![0xca, 0xfe, 0xba, 0xbe];
            raw.extend([0u8; 28]);
            raw
        },
        {
            // truncated load commands
            let mut raw = macho();
            raw.truncate(40);
            raw
        },
        {
            // no macOS platform build version
            let mut raw = macho();
            raw[32..36].copy_from_slice(&0x99_u32.to_le_bytes());
            raw
        },
    ];
    for raw in cases {
        let fixture = Fixture::new();
        fixture.write_executable(CORE_PATH, &raw);
        let runner = standard_runner(default_values());
        let error = inspect(&fixture, &runner).expect_err("not an arm64 macOS executable");
        assert_eq!(error.code(), Code::BundleMismatch);
        if !raw.is_empty() {
            assert_eq!(
                error.detail(),
                "staged app executable is not an arm64 macOS Mach-O"
            );
        }
    }
}

#[test]
fn missing_or_non_private_members_are_refused() {
    for relative in [
        "Contents/Info.plist",
        GUI_PATH,
        CORE_PATH,
        "Contents/Resources/release-build.json",
        "Contents/Resources/core-runtime-contract.json",
    ] {
        let fixture = Fixture::new();
        fixture.remove(relative);
        let runner = standard_runner(default_values());
        let error = inspect(&fixture, &runner).expect_err("a missing member is fatal");
        assert!(
            matches!(
                error.code(),
                Code::BundleMismatch | Code::AppContractInvalid
            ),
            "{relative}: {error}"
        );
    }

    let fixture = Fixture::new();
    let path = fixture.app.join(CORE_PATH);
    fs::set_permissions(&path, Permissions::from_mode(0o666)).unwrap();
    let runner = standard_runner(default_values());
    let error = inspect(&fixture, &runner).expect_err("a group-writable member is unsafe");
    assert_eq!(error.code(), Code::BundleMismatch);
}

#[test]
fn the_current_renamed_core_is_the_release_layout() {
    let fixture = Fixture::new();
    let runner = standard_runner(default_values());
    let bound = inspect(&fixture, &runner).expect("the current Core name is accepted");
    assert_eq!(bound.core().binary_sha256(), fixture.core_sha256);
    assert!(fixture.app.join(CORE_PATH).is_file());
    assert!(!fixture.app.join(LEGACY_CORE_PATH).exists());
}

#[test]
fn a_bundle_with_only_a_previous_core_name_is_refused_before_any_tool_runs() {
    let fixture = Fixture::new();
    fixture.use_legacy_core();
    let runner = standard_runner(default_values());
    let error = inspect(&fixture, &runner).expect_err("a previous Core name is not a Sluice App");
    assert_eq!(error.code(), Code::BundleMismatch);
    assert_eq!(error.detail(), "staged app Core executable is missing");
    assert!(
        runner.calls.borrow().is_empty(),
        "no tool runs before the package identity is accepted"
    );
}

#[test]
fn a_previous_core_installed_app_is_not_an_old_sluice_side() {
    let fixture = Fixture::installed();
    fixture.use_legacy_core();
    let runner = standard_runner(default_values());
    let error = bundle::inspect_installed_app_with_runner(&fixture.app, &runner)
        .expect_err("a previous-generation installed App is not the Sluice old side");
    assert_eq!(error.code(), Code::BundleMismatch);
    assert_eq!(error.detail(), "staged app Core executable is missing");
    assert!(runner.calls.borrow().is_empty());
}

#[test]
fn both_core_names_fail_closed_before_any_tool_runs() {
    type Layout = Box<dyn Fn(&Fixture)>;
    // A copied second Core, a hardlink alias and a symlink alias are all a
    // second name in the App, so none may select the Core.
    let mut dual_layouts: Vec<Layout> = vec![
        Box::new(|fixture| {
            fixture.write_executable(LEGACY_CORE_PATH, &macho());
        }),
        Box::new(|fixture| {
            fs::hard_link(
                fixture.app.join(CORE_PATH),
                fixture.app.join(LEGACY_CORE_PATH),
            )
            .unwrap();
        }),
        Box::new(|fixture| {
            symlink(CORE_PATH, fixture.app.join(LEGACY_CORE_PATH)).unwrap();
        }),
    ];
    for (index, add_second_name) in dual_layouts.drain(..).enumerate() {
        let fixture = Fixture::new();
        add_second_name(&fixture);
        let runner = standard_runner(default_values());
        let error = inspect(&fixture, &runner).expect_err("two Core names are ambiguous");
        assert_eq!(error.code(), Code::BundleMismatch, "layout {index}");
        assert_eq!(
            error.detail(),
            "staged app does not carry exactly one Core executable",
            "layout {index}"
        );
        assert!(
            runner.calls.borrow().is_empty(),
            "no tool runs before the layout is ambiguous: layout {index}"
        );
    }
}

#[test]
fn a_missing_core_is_refused_before_any_tool_runs() {
    let fixture = Fixture::new();
    fixture.remove(CORE_PATH);
    let runner = standard_runner(default_values());
    let error = inspect(&fixture, &runner).expect_err("a missing Core is fatal");
    assert_eq!(error.code(), Code::BundleMismatch);
    assert_eq!(error.detail(), "staged app Core executable is missing");
    assert!(runner.calls.borrow().is_empty());
}

#[test]
fn the_sealed_release_build_must_name_the_staged_core() {
    // The Sluice App carries `sluice` but the sealed build still names the
    // previous `router`: only the name binding differs, so it must refuse.
    let fixture = Fixture::new();
    fixture.seal_core_name(LEGACY_CORE_EXECUTABLE);
    let runner = standard_runner(default_values());
    let error = inspect(&fixture, &runner).expect_err("the sealed name must match");
    assert_eq!(error.code(), Code::AppContractInvalid);
    assert_eq!(error.detail(), "sealed release build identity is invalid");
}

#[test]
fn a_sealed_release_build_with_a_repeated_binary_key_is_refused() {
    // The repeated key's last digest matches the staged Core, so a map that
    // silently kept only the last value would accept this build. The release
    // reader refuses every repeated key, and so must the updater, before the
    // duplicate can be hidden.
    let duplicate = format!(
        r#"{{"version":"{VERSION}","commit":"{COMMIT}","binary_digest_kind":"unsigned_macho_sha256","binaries":{{"{CORE_EXECUTABLE}":"{}","sluice-gui":"{GUI_CODE}","{CORE_EXECUTABLE}":"{CORE_CODE}"}}}}"#,
        "9".repeat(64)
    );
    let fixture = Fixture::new();
    fixture.write_resource(
        "Contents/Resources/release-build.json",
        duplicate.as_bytes(),
    );
    let error = inspect(&fixture, &standard_runner(default_values()))
        .expect_err("a repeated binary key is invalid");
    assert_eq!(error.code(), Code::AppContractInvalid);
    assert_eq!(error.detail(), "sealed release build identity is invalid");
}

#[test]
fn a_sealed_release_build_with_both_core_names_is_refused() {
    let build = format!(
        r#"{{"version":"{VERSION}","commit":"{COMMIT}","binary_digest_kind":"unsigned_macho_sha256","verification":{{"status":"not_run","scope":"external","commit":"{COMMIT}","source_clean":true,"gates":[]}},"binaries":{{"{CORE_EXECUTABLE}":"{CORE_CODE}","{LEGACY_CORE_EXECUTABLE}":"{CORE_CODE}"}},"toolchains":{{}}}}"#
    );
    let fixture = Fixture::new();
    fixture.write_resource("Contents/Resources/release-build.json", build.as_bytes());
    let runner = standard_runner(default_values());
    let error = inspect(&fixture, &runner).expect_err("two sealed Core names are ambiguous");
    assert_eq!(error.code(), Code::AppContractInvalid);
}

#[test]
fn app_root_must_be_the_absolute_private_bundle_name() {
    let fixture = Fixture::new();
    let runner = standard_runner(default_values());
    for path in [
        PathBuf::from("Sluice.app"),
        fixture.app.with_file_name("Other.app"),
        fixture.app.join("Contents"),
        fixture.app.join("Contents/.."),
    ] {
        let error = bundle::inspect_staged_app_with_runner(&path, &runner)
            .expect_err("a different app path is refused");
        assert_eq!(error.code(), Code::BundleMismatch);
    }
    assert!(
        runner.calls.borrow().is_empty(),
        "no tool runs before the path is accepted"
    );
}

#[test]
fn release_build_and_core_contract_must_bind_the_same_identity() {
    let cases: Vec<(String, String)> = vec![
        (
            release_build("0.1.31", COMMIT, CORE_CODE, GUI_CODE),
            core_contract(VERSION, COMMIT, CORE_CODE),
        ),
        (
            release_build(VERSION, OTHER_COMMIT, CORE_CODE, GUI_CODE),
            core_contract(VERSION, COMMIT, CORE_CODE),
        ),
        (
            release_build(VERSION, COMMIT, CORE_CODE, GUI_CODE),
            core_contract("0.1.31", COMMIT, CORE_CODE),
        ),
        (
            release_build(VERSION, COMMIT, CORE_CODE, GUI_CODE),
            core_contract(VERSION, OTHER_COMMIT, CORE_CODE),
        ),
    ];
    for (build, contract) in cases {
        let fixture = Fixture::new();
        fixture.write_resource("Contents/Resources/release-build.json", build.as_bytes());
        fixture.write_resource(
            "Contents/Resources/core-runtime-contract.json",
            contract.as_bytes(),
        );
        let runner = standard_runner(default_values());
        assert!(
            inspect(&fixture, &runner).is_err(),
            "identity mismatch is refused"
        );
    }
}

#[test]
fn core_contract_invariants_are_enforced() {
    let mutations: Vec<(&str, &str)> = vec![
        ("\"schema_version\":1", "\"schema_version\":2"),
        ("\"os\":\"darwin\"", "\"os\":\"linux\""),
        ("\"arch\":\"arm64\"", "\"arch\":\"x86_64\""),
        ("\"min_system\":\"26.0\"", "\"min_system\":\"14.0\""),
        ("\"major\":1", "\"major\":2"),
        ("\"minor\":0", "\"minor\":4294967296"),
        ("[\"idle_stop\"", "[\"IDLE_STOP\""),
        ("[\"idle_stop\"", "[\"idle_stop:bad\""),
        ("\"snapshot-v3-configured-v1\"", "\"snapshot-v2\""),
        ("\"configuration-v3-v1\"", "\"configuration-v2\""),
    ];
    for (from, to) in mutations {
        let fixture = Fixture::new();
        let contract = core_contract(VERSION, COMMIT, CORE_CODE).replacen(from, to, 1);
        assert_ne!(
            contract,
            core_contract(VERSION, COMMIT, CORE_CODE),
            "{from}"
        );
        fixture.write_resource(
            "Contents/Resources/core-runtime-contract.json",
            contract.as_bytes(),
        );
        let runner = standard_runner(default_values());
        let error = inspect(&fixture, &runner).expect_err("contract invariant is enforced");
        assert_eq!(error.code(), Code::AppContractInvalid, "{from}");
    }
}

#[test]
fn contract_code_digest_must_match_the_sealed_release_build() {
    let fixture = Fixture::new();
    fixture.write_resource(
        "Contents/Resources/release-build.json",
        release_build(VERSION, COMMIT, OTHER_SHA, GUI_CODE).as_bytes(),
    );
    let runner = standard_runner(default_values());
    let error = inspect(&fixture, &runner).expect_err("code digests disagree");
    assert_eq!(error.code(), Code::ExecutableDigestMismatch);
}

#[test]
fn release_build_rejects_unknown_or_extra_binaries() {
    let build = format!(
        r#"{{"version":"{VERSION}","commit":"{COMMIT}","binary_digest_kind":"unsigned_macho_sha256","binaries":{{"{CORE_EXECUTABLE}":"{CORE_CODE}","sluice-gui":"{GUI_CODE}","extra":"{}"}}}}"#,
        "9".repeat(64)
    );
    let fixture = Fixture::new();
    fixture.write_resource("Contents/Resources/release-build.json", build.as_bytes());
    let runner = standard_runner(default_values());
    assert!(inspect(&fixture, &runner).is_err());

    let build = release_build(VERSION, COMMIT, CORE_CODE, GUI_CODE).replacen(
        "\"binaries\"",
        "\"extra\":true,\"binaries\"",
        1,
    );
    let fixture = Fixture::new();
    fixture.write_resource("Contents/Resources/release-build.json", build.as_bytes());
    let runner = standard_runner(default_values());
    assert!(inspect(&fixture, &runner).is_err());
}

#[test]
fn mismatched_expectations_never_yield_an_installable_token() {
    let cases: Vec<ExpectedBundle<'static>> = vec![
        ExpectedBundle::new("0.1.31", COMMIT, TEAM_ID).unwrap(),
        ExpectedBundle::new(VERSION, OTHER_COMMIT, TEAM_ID).unwrap(),
        ExpectedBundle::new(VERSION, COMMIT, TEAM_ID)
            .unwrap()
            .with_bundle_build("51")
            .unwrap(),
        ExpectedBundle::new(VERSION, COMMIT, TEAM_ID)
            .unwrap()
            .with_core_code_sha256(OTHER_SHA)
            .unwrap(),
        ExpectedBundle::new(VERSION, COMMIT, TEAM_ID)
            .unwrap()
            .with_core_binary_sha256(OTHER_SHA)
            .unwrap(),
    ];
    for expected in cases {
        let fixture = Fixture::new();
        let runner = standard_runner(default_values());
        let error =
            verify(&fixture, &runner, &expected).expect_err("a mismatched expectation is refused");
        assert!(matches!(
            error.code(),
            Code::BundleMismatch | Code::ExecutableDigestMismatch | Code::BinaryDigestMismatch
        ));
    }
}

#[test]
fn matching_expectations_bind_all_supplied_values() {
    let fixture = Fixture::new();
    let expected = ExpectedBundle::new(VERSION, COMMIT, TEAM_ID)
        .unwrap()
        .with_bundle_build(BUILD)
        .unwrap()
        .with_core_code_sha256(CORE_CODE)
        .unwrap()
        .with_core_binary_sha256(&fixture.core_sha256)
        .unwrap();
    let runner = standard_runner(default_values());
    let verified = verify(&fixture, &runner, &expected).expect("every expectation matches");
    assert_eq!(verified.app_path(), fixture.app);
    let metadata = fs::metadata(&fixture.app).expect("staged App metadata");
    assert_eq!(verified.app_node(), (metadata.dev(), metadata.ino()));
    assert_eq!(verified.bound().commit(), COMMIT);
}

fn installed_expectation(fixture: &Fixture) -> ExpectedInstalled<'_> {
    ExpectedInstalled::new(VERSION, COMMIT, BUILD, &fixture.core_sha256)
        .expect("fixture installed identity")
}

#[test]
fn installed_app_is_authenticated_under_the_installed_ownership_policy() {
    let fixture = Fixture::installed();
    let runner = standard_runner(default_values());

    // A group/other searchable parent is normal for an installed App and is
    // not the private staging tree the staged verifier requires.
    let staged = bundle::inspect_staged_app_with_runner(&fixture.app, &runner)
        .expect_err("an installed parent is not private staging");
    assert_eq!(staged.code(), Code::BundleMismatch);
    assert!(
        runner.calls.borrow().is_empty(),
        "no tool runs before the path policy accepts the tree"
    );

    let installed =
        bundle::inspect_installed_app_with_runner(&fixture.app, &runner).expect("installed app");
    assert_eq!(installed.version(), VERSION);
    assert_eq!(installed.commit(), COMMIT);
    assert_eq!(installed.bundle_build(), BUILD);
    assert_eq!(installed.team_id(), TEAM_ID);
    assert_eq!(installed.core().binary_sha256(), fixture.core_sha256);
    assert_eq!(
        installed.core().build_id(),
        format!("{COMMIT}-{}", fixture.core_sha256)
    );
    assert_eq!(installed.release_patch(), Some(30));
    let metadata = fs::metadata(&fixture.app).expect("installed App metadata");
    assert_eq!(installed.app_node(), (metadata.dev(), metadata.ino()));

    let calls = runner.calls.borrow();
    let codesign = calls
        .iter()
        .find(|call| call.program == Path::new(CODESIGN))
        .expect("installed App is code-signed");
    assert!(codesign
        .args
        .contains(&OsString::from(format!("-R={CODE_REQUIREMENT}"))));
    assert_eq!(
        codesign.args.last(),
        Some(&fixture.app.as_os_str().to_owned()),
        "the installed path is the one verified"
    );
}

#[test]
fn installed_app_identity_pins_are_required_exactly() {
    let fixture = Fixture::installed();
    let runner = standard_runner(default_values());
    let expected = installed_expectation(&fixture);
    let installed = bundle::verify_installed_app_with_runner(&fixture.app, &expected, &runner)
        .expect("pinned identity matches");
    assert_eq!(installed.app_path(), fixture.app);

    let wrong_version =
        ExpectedInstalled::new("0.1.31", COMMIT, BUILD, &fixture.core_sha256).unwrap();
    let wrong_commit =
        ExpectedInstalled::new(VERSION, OTHER_COMMIT, BUILD, &fixture.core_sha256).unwrap();
    let wrong_build = ExpectedInstalled::new(VERSION, COMMIT, "51", &fixture.core_sha256).unwrap();
    let wrong_core = ExpectedInstalled::new(VERSION, COMMIT, BUILD, OTHER_SHA).unwrap();
    for (expected, code) in [
        (wrong_version, Code::BundleMismatch),
        (wrong_commit, Code::BundleMismatch),
        (wrong_build, Code::BundleMismatch),
        (wrong_core, Code::BinaryDigestMismatch),
    ] {
        let runner = standard_runner(default_values());
        let error = bundle::verify_installed_app_with_runner(&fixture.app, &expected, &runner)
            .expect_err("a rebuilt or different old App is refused");
        assert_eq!(error.code(), code);
    }
}

#[test]
fn installed_app_refuses_group_writable_members_and_unsafe_parents() {
    let fixture = Fixture::installed();
    let runner = standard_runner(default_values());
    fs::set_permissions(fixture.app.join(CORE_PATH), Permissions::from_mode(0o666)).unwrap();
    let error = bundle::inspect_installed_app_with_runner(&fixture.app, &runner)
        .expect_err("a group-writable member is unsafe");
    assert_eq!(error.code(), Code::BundleMismatch);

    // A world-writable install parent can be replaced behind the caller's back.
    let fixture = Fixture::installed();
    let parent = fixture.app.parent().unwrap();
    fs::set_permissions(parent, Permissions::from_mode(0o777)).unwrap();
    let error = bundle::inspect_installed_app_with_runner(&fixture.app, &runner)
        .expect_err("a world-writable parent is unsafe");
    assert_eq!(error.code(), Code::BundleMismatch);

    // An installed App reached through a symlink is not the canonical named
    // bundle the caller asked to authenticate.
    let fixture = Fixture::installed();
    let link = fixture.app.with_file_name("Linked.app");
    symlink("Sluice.app", &link).unwrap();
    let error = bundle::inspect_installed_app_with_runner(&link, &runner)
        .expect_err("a symlinked App name is refused");
    assert_eq!(error.code(), Code::BundleMismatch);
}

#[test]
fn the_installed_token_exposes_the_measured_identity_and_node() {
    let fixture = Fixture::installed();
    let runner = standard_runner(default_values());
    let installed = bundle::verify_installed_app_with_runner(
        &fixture.app,
        &installed_expectation(&fixture),
        &runner,
    )
    .expect("pinned installed identity");
    assert_eq!(installed.app_path(), fixture.app);
    assert_eq!(installed.bound().version(), VERSION);
    assert_eq!(
        installed.bound().core().binary_sha256(),
        fixture.core_sha256
    );
    let metadata = fs::metadata(&fixture.app).expect("installed App metadata");
    assert_eq!(installed.app_node(), (metadata.dev(), metadata.ino()));
    assert_eq!(installed.bound().app_node(), installed.app_node());
}

#[test]
fn a_team_other_than_the_pinned_developer_id_is_refused_before_any_tool() {
    let error = ExpectedBundle::new(VERSION, COMMIT, "AAAAAAAAAA")
        .err()
        .expect("a foreign team is refused");
    assert_eq!(error.code(), Code::TeamMismatch);
    for invalid in [
        ExpectedBundle::new("0.2.0", COMMIT, TEAM_ID),
        ExpectedBundle::new(VERSION, &"A".repeat(40), TEAM_ID),
        ExpectedBundle::new(VERSION, COMMIT, "xd63jv858g"),
    ] {
        let error = invalid.err().expect("invalid expectations are refused");
        assert_eq!(error.code(), Code::InvalidRequest);
    }
    for value in ["", "0", "0.1.030", "0.1.30-beta", "0.1.30\n"] {
        let result = ExpectedBundle::new(value, COMMIT, TEAM_ID)
            .and_then(|value| value.with_bundle_build("0"));
        assert!(result.is_err(), "{value:?}");
    }
}

#[test]
fn a_bundle_changed_during_native_tools_is_refused() {
    let fixture = Fixture::new();
    let core = fixture.app.join(CORE_PATH);
    let changed = RefCell::new(false);
    let runner = FakeRunner::new(Box::new(move |call| {
        match call.program.to_str().unwrap_or("") {
            CODESIGN => Ok(ok(b"")),
            SYSPOLICY_CHECK => Ok(ok(br#"{"output": []}"#)),
            PLUTIL => {
                // Swap the Core only after the signature and distribution
                // checks passed, exactly the window a malicious bundle could
                // use to replace signed bytes between checks.
                if !*changed.borrow() {
                    let mut bytes = fs::read(&core).unwrap();
                    bytes.push(0);
                    fs::write(&core, bytes).unwrap();
                    *changed.borrow_mut() = true;
                }
                let key = call.args[1].to_str().unwrap_or("");
                let value = default_values()
                    .into_iter()
                    .find(|(candidate, _)| *candidate == key)
                    .map(|(_, value)| value);
                Ok(ok(value.unwrap_or("").as_bytes()))
            }
            _ => Ok(ok(b"")),
        }
    }));
    let error = inspect(&fixture, &runner).expect_err("a changed member is refused");
    assert_eq!(error.code(), Code::BundleMismatch);
    assert_eq!(error.detail(), "staged app changed during verification");
}

#[test]
fn the_measured_core_digest_follows_the_signed_bytes() {
    let fixture = Fixture::new();
    let before =
        inspect(&fixture, &standard_runner(default_values())).expect("fixture bundle is authentic");
    let mut different = macho();
    different.push(0);
    let new_digest = fixture.rewrite_core(&different);
    let after =
        inspect(&fixture, &standard_runner(default_values())).expect("fixture bundle is authentic");
    assert_eq!(before.core().binary_sha256(), fixture.core_sha256);
    assert_eq!(after.core().binary_sha256(), new_digest);
    assert_ne!(before.core().binary_sha256(), after.core().binary_sha256());
}

#[test]
fn symmetry_of_tool_paths_is_exactly_stock_macos() {
    for tool in [CODESIGN, SYSPOLICY_CHECK, PLUTIL] {
        let path = Path::new(tool);
        assert!(path.is_absolute(), "{tool}");
        assert_eq!(path.parent(), Some(Path::new("/usr/bin")), "{tool}");
    }
    assert_eq!(CODESIGN, "/usr/bin/codesign");
    assert_eq!(SYSPOLICY_CHECK, "/usr/bin/syspolicy_check");
    assert_eq!(PLUTIL, "/usr/bin/plutil");
}

/// One real read-only probe: an unsigned fixture is refused by the stock
/// `codesign`, and no `plutil` work is attempted afterwards.
#[test]
fn real_codesign_rejects_the_unsigned_fixture_and_stops() {
    let fixture = Fixture::new();
    let error = bundle::inspect_staged_app(&fixture.app).expect_err("unsigned fixture is refused");
    assert_eq!(error.code(), Code::SignatureInvalid);
    assert_eq!(
        error.detail(),
        "staged app does not satisfy the pinned Developer ID requirement"
    );
}

/// One real read-only probe: the stock `plutil` extracts typed values from the
/// fixture XML plist exactly as the production path does.
#[test]
fn real_plutil_parses_the_fixture_xml_plist() {
    let raw = xml_plist();
    for (key, expected) in default_values() {
        let value = value_of(raw.as_bytes(), key).expect("stock plutil extracts the fixture value");
        assert_eq!(value, expected, "{key}");
    }
    assert!(value_of(b"not a plist", "CFBundleIdentifier").is_err());
}

/// A real binary property list with the exact six pinned fixture values,
/// produced once by `plistlib.FMT_BINARY` and embedded as synthetic metadata.
const BINARY_INFO_PLIST: &str = concat!(
    "YnBsaXN0MDDWAQIDBAUGBwgJCgsMXxASQ0ZCdW5kbGVFeGVjdXRhYmxlXxASQ0ZCdW5kbGVJ",
    "ZGVudGlmaWVyXxATQ0ZCdW5kbGVQYWNrYWdlVHlwZV8QGkNGQnVuZGxlU2hvcnRWZXJzaW9u",
    "U3RyaW5nXxAPQ0ZCdW5kbGVWZXJzaW9uXxAWTFNNaW5pbXVtU3lzdGVtVmVyc2lvblpzbHVp",
    "Y2UtZ3VpXxAQbG9jYWwuc2x1aWNlLmd1aVRBUFBMVjAuMS4zMFI1MFQyNi4wCBUqP1VyhJ2o",
    "u8DHygAAAAAAAAEBAAAAAAAAAA0AAAAAAAAAAAAAAAAAAADP",
);

#[test]
fn real_plutil_parses_the_fixture_binary_plist() {
    let raw = STANDARD.decode(BINARY_INFO_PLIST).expect("fixture base64");
    assert!(raw.starts_with(b"bplist00"));
    for (key, expected) in default_values() {
        let value = value_of(&raw, key).expect("stock plutil extracts the binary fixture");
        assert_eq!(value, expected, "{key}");
    }
}

fn value_of(plist: &[u8], key: &str) -> Result<String, BundleError> {
    let args = vec![
        OsString::from("-extract"),
        OsString::from(key),
        OsString::from("raw"),
        OsString::from("-expect"),
        OsString::from("string"),
        OsString::from("-o"),
        OsString::from("-"),
        OsString::from("--"),
        OsString::from("-"),
    ];
    let output = SystemRunner.run(
        Path::new(PLUTIL),
        &args,
        Some(plist),
        Duration::from_secs(10),
        64 * 1024,
    )?;
    if !output.success {
        return Err(BundleError::new(
            Code::BundleMismatch,
            "Info.plist value is missing",
        ));
    }
    let mut value = output.stdout;
    if value.last() == Some(&b'\n') {
        value.pop();
    }
    String::from_utf8(value).map_err(|_| BundleError::new(Code::BundleMismatch, "not text"))
}

#[test]
fn system_runner_bounds_output_and_reports_a_missing_tool() {
    let output = SystemRunner
        .run(
            Path::new("/bin/echo"),
            &[OsString::from("hello")],
            None,
            Duration::from_secs(5),
            1024,
        )
        .expect("echo runs");
    assert!(output.success);
    assert_eq!(output.stdout, b"hello\n");

    let error = SystemRunner
        .run(
            Path::new("/usr/bin/definitely-not-a-tool-xyz"),
            &[],
            None,
            Duration::from_secs(5),
            1024,
        )
        .expect_err("missing tool fails closed");
    assert_eq!(error.code(), Code::Unsupported);

    let output = SystemRunner
        .run(
            Path::new("/bin/sh"),
            &[OsString::from("-c"), OsString::from("printf 1234567890")],
            None,
            Duration::from_secs(5),
            4,
        )
        .expect_err("over-limit output is refused");
    assert_eq!(output.code(), Code::TooLarge);
}

#[test]
fn system_runner_kills_a_timed_out_tool() {
    let started = std::time::Instant::now();
    let error = SystemRunner
        .run(
            Path::new("/bin/sleep"),
            &[OsString::from("30")],
            None,
            Duration::from_millis(150),
            1024,
        )
        .expect_err("timeout fails closed");
    assert_eq!(error.code(), Code::Timeout);
    assert!(started.elapsed() < Duration::from_secs(5));
}

#[test]
fn production_entry_points_use_the_system_runner_and_fail_on_the_unsigned_fixture() {
    let fixture = Fixture::installed();
    assert!(bundle::inspect_staged_app(&fixture.app).is_err());
    let expected = expectation();
    assert!(bundle::verify_staged_app(&fixture.app, &expected).is_err());
    // The installed-App production entry applies the same stock tools; the
    // unsigned fixture is rejected rather than yielding an old-App token.
    assert!(bundle::inspect_installed_app(&fixture.app).is_err());
    let old = ExpectedInstalled::new(VERSION, COMMIT, BUILD, &fixture.core_sha256).unwrap();
    assert!(bundle::verify_installed_app(&fixture.app, &old).is_err());
    // The public token types are not directly constructible from this crate's
    // test target: only the verifying entries may produce them.
    let _ = OsStr::new(BUNDLE_IDENTIFIER);
    let _: Option<BoundBundle> = None;
}
