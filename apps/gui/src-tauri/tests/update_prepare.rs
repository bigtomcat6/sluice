#![cfg(target_os = "macos")]

//! Offline integration test for the single download-to-verified-staging
//! preparation chain and the typed native install entry that consumes it.
//!
//! The archive and `.sig` are a disposable minisign fixture produced once for
//! this test. Its private key is not in the repository, and the App tree inside
//! it is synthetic; the native `codesign`, `syspolicy_check` and `plutil`
//! boundary is replaced by a recording runner. Nothing here touches the
//! installed App, `/Applications`, the Keychain, the network or a
//! real release pin.
//!
//! The tests exercise the actual opaque `DownloadedUpdate` from
//! `update::github::download` (unlinked archive descriptor plus `.sig`), then
//! the real streaming minisign verifier, the real safe extractor, the real
//! staged-bundle verifier and the real two-parent directory exchange. The
//! production preparation entry is also checked to reject a differently
//! signed fixture archive against the provisioned release pin before extraction.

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
mod prepare;
#[path = "../src/update/signature.rs"]
#[allow(dead_code)]
mod signature;
#[path = "../src/update/trusted_key.rs"]
mod trusted_key;

use base64::{engine::general_purpose::STANDARD, Engine};
use bundle::{
    BundleError, ExpectedInstalled, Runner, ToolOutput, BUNDLE_IDENTIFIER, CODESIGN,
    GUI_EXECUTABLE, MINIMUM_SYSTEM_VERSION, PLUTIL, SYSPOLICY_CHECK, TEAM_ID,
};
use error::Code;
use github::{
    DownloadedUpdate, GitHub, ReleaseTarget, ResponseBody, Token, Transport, TransportError,
    TransportRequest, TransportResponse, Version,
};
use install::{InstallError, InstallLocation};
use prepare::{prepare_downloaded_update, prepare_downloaded_update_with, PrepareError};
use serde_json::json;
use signature::TrustedKey;
use std::{
    cell::RefCell,
    collections::HashMap,
    ffi::OsString,
    fs::{self, File, Permissions},
    io,
    os::unix::fs::PermissionsExt,
    path::{Path, PathBuf},
    time::Duration,
};
use tempfile::{Builder, TempDir};

const API: &str = "https://api.github.com/repos/bigtomcat6/sluice";
const VERSION: &str = "0.1.30";
const TAG: &str = "v0.1.30";
const COMMIT: &str = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa";
const OTHER_COMMIT: &str = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb";
const BUILD: &str = "50";
const ARCHIVE_NAME: &str = "Sluice-0.1.30-macos-arm64.app.tar.gz";
const CORE_SHA256: &str = "ed7451a356c4e23de4168105420896ec113b3fecb5e29f3abec82883382362ba";
const OLD_VERSION: &str = "0.1.29";
const OLD_BUILD: &str = "49";
const OLD_COMMIT: &str = "cccccccccccccccccccccccccccccccccccccccc";
const OLD_CORE_CODE: &str = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa";
const OLD_GUI_CODE: &str = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb";
const RELEASE_ID: u64 = 10_030;
const MANIFEST_ID: u64 = 20_030;
const ARCHIVE_ID: u64 = 30_030;
const SIGNATURE_ID: u64 = 40_030;

const PUBLIC_KEY_BASE64: &str = concat!(
    "dW50cnVzdGVkIGNvbW1lbnQ6IG1pbmlzaWduIHB1YmxpYyBrZXkgRURDMEJGMDAzNTU5NzYz",
    "OApSV1R0d0w4QU5WbDJPTnh5eFZVR3pjaXM4V3I3bFI0dytmNUNjOXliVlRwZ2lhalRjOEJz",
    "N05oVgo=",
);
const SIGNATURE_BASE64: &str = concat!(
    "dW50cnVzdGVkIGNvbW1lbnQ6IHNpZ25hdHVyZSBmcm9tIHRocm93YXdheSBzbHVpY2UgdGVz",
    "dCBrZXkKUlVUdHdMOEFOVmwyT0tZZHArVmxMOUkxV1c0TFBFUGpoam94QnVnblZld0Z1YU9s",
    "Smlaa0FJZ0pGQ0JPZjRHTEFmQ3EyaHQvTXJiZTlhMlI4ajRQMW9OMjZEbnM3QTZEWGdjPQp0",
    "cnVzdGVkIGNvbW1lbnQ6IHRpbWVzdGFtcDoxNzk1NDI1Nzg0CWZpbGU6U2x1aWNlLTAuMS4z",
    "MC1tYWNvcy1hcm02NC5hcHAudGFyLmd6CXZlcnNpb246MC4xLjMwCldvQVhWTElzMnYzZmpm",
    "TGVZRkplNXNTa1VxTXVFTkRSampPN01TR2MzVTNxT3grcmI1Mk40aU5XQTArbVppcmVwNiti",
    "ZmtFNE1JOHNzQTVlcFIwU0FnPT0K",
);
const ARCHIVE_BASE64: &str = concat!(
    "H4sICDJkDmsC/1NsdWljZS0wLjEuMzAtbWFjb3MtYXJtNjQuYXBwLnRhcgDtWFGP0zgQLveI",
    "+AHonlZ5ZdMmadMiVIoAgYQEuhXl7gWhyOu4rVnHjmyn7Ar1N/JL7g/cw4kZJ6Xbbu/Est0W",
    "CX9SFTvjmYxnMp8nHYuKU9YmZdlp3RYiwCBN3RWwed0yHgzSqHWUtvaAylii4ZGtXxPjVf6f",
    "K2mZtKZz8PzHcdpLff4Plf83hP4x7hwy/0kaDXz+D5t/4yThtOK3nv/BZv57KVyOIp//W8eX",
    "f/7+916rdQfHv7Xqwf1L8qSZuwWt35ufx69S/3vh/yv13x3EfV//vv49DlH/b5lRlaZsV18C",
    "1+//umns+7+fIP9UaRbqSlpesJCCXBNq2x+NktfNf7/X+6/8x70kWc9/EvW7qef/feBzYOiM",
    "FSSbM224ksGj+Dj4Ng6idtzuRsFxQFVRcAt3yHfC6eQsMzOSpH1QpDcEGFQG7OREf+ISZkTT",
    "GTqki34PpgWXmbkwlhVwM+m30euCSDJlOuMlDR59hulHpd0OYTGOogV4SUpyygW3nIH59wHP",
    "BXhtVYmPoJbPiWUwnCioiOX9pV31SbI8o/AOqSKbx5ckMyJzNZlkVBC+IVIl08RCfDPNTCUs",
    "Sj9gtKC8lMiWZYYOG0lKM1MY9+UwnHexEid8WmmWh87ycu6sYqgvz1EBVi3cFgpiDRquV2Tg",
    "toD1eAnnGEQKNoEDOBEYaibn9QMKPm1cFizHPXzL6uSGAONaVRZMIquAwXoW4iycDx7UGQ2V",
    "ZLUnhhl8NbNTLnMup5c2C8FohGEjNM2+S8K1WwsBdcSWnVZc5BnPQR1ssjmHTVOGs8XC8/+K",
    "/zUTjBgWunhdm/e/k/+j/pX+fxB3E8//++H/HZE91BzRF1nOp8zY7AwqEPQrafgUKbIgdKaW",
    "rOEOGD7htOErKEtLbIWMI5XNoN/AQqfAk8hB50AHkogfdKspeArvMTzJ6oodB1NgdKT6D4vG",
    "bcf84IWrhd0cVat/z/DIuiGQxKxSgs4Il+jq7lhqW/2/khPVLgU3dnf9///Wfze52v/77/+9",
    "YPjkvBBHDQc8DmJom47gLFR4fj4O/nz3MnwYPBndHbrXYX3daJhzakfDM3Yxev7yWSWhcXrl",
    "uocJZ3rYwftDY/HoHQlFiWjXRdGGohh2GsGa9otzRitLTgVb114V03a9E0LPoLV6d1FuKD49",
    "OXm9XWU8U9r+VW9n7OTrmjUXbtdt1NYV0o3Fr8dvuORFVYxdB7NVB7vUlVanDmfHhXp01/83",
    "4eHh4eHh4eHhsXt8BVLNg8cAKAAA",
);

// --------------------------------------------------------------------------
// Temporary roots
// --------------------------------------------------------------------------

struct Scratch {
    _root: TempDir,
    base: PathBuf,
    home: PathBuf,
    staging: PathBuf,
    readonly: PathBuf,
    canary: PathBuf,
}

impl Scratch {
    fn new() -> Self {
        let root = Builder::new()
            .prefix("mr-prepare-fixture-")
            .tempdir()
            .expect("temporary fixture root");
        let base = fs::canonicalize(root.path()).expect("canonical fixture root");
        let home = base.join("home");
        fs::create_dir(&home).expect("fixture home");
        fs::set_permissions(&home, Permissions::from_mode(0o700)).expect("private fixture home");
        let applications = home.join("Applications");
        fs::create_dir(&applications).expect("fixture applications");
        fs::set_permissions(&applications, Permissions::from_mode(0o700))
            .expect("private applications");
        let staging = base.join("staging");
        fs::create_dir(&staging).expect("download staging");
        fs::set_permissions(&staging, Permissions::from_mode(0o700))
            .expect("private download staging");
        let readonly = base.join("readonly");
        fs::create_dir(&readonly).expect("read-only staging parent");
        fs::set_permissions(&readonly, Permissions::from_mode(0o500))
            .expect("read-only staging parent mode");
        let canary = base.join("canary");
        fs::create_dir(&canary).expect("canary root");
        fs::create_dir(canary.join("Sluice.app")).expect("installed canary App");
        fs::write(canary.join("sentinel"), b"untouched").expect("canary sentinel");
        fs::write(
            canary.join("Sluice.app").join("Info.plist"),
            b"installed canary",
        )
        .expect("installed canary bundle");
        Self {
            _root: root,
            base,
            home,
            staging,
            readonly,
            canary,
        }
    }

    fn applications(&self) -> PathBuf {
        self.home.join("Applications")
    }

    fn installed_app(&self) -> PathBuf {
        self.applications().join("Sluice.app")
    }

    /// Write a complete synthetic installed App under the fixture applications
    /// directory and return the measured signed Core digest.
    fn install_old_app(&self, version: &str, build: &str, commit: &str, core: &[u8]) -> String {
        let app = self.installed_app();
        if app.exists() {
            fs::remove_dir_all(&app).expect("replace old fixture App");
        }
        fs::create_dir_all(app.join("Contents/MacOS")).expect("old App MacOS");
        fs::create_dir_all(app.join("Contents/Resources")).expect("old App Resources");
        for path in [
            &app,
            &app.join("Contents"),
            &app.join("Contents/MacOS"),
            &app.join("Contents/Resources"),
        ] {
            fs::set_permissions(path, Permissions::from_mode(0o755)).expect("old App directory");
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
        hex(core)
    }

    /// Names created below the download staging parent. The archive name must
    /// already be unlinked; a successful preparation leaves exactly its one
    /// private extraction directory.
    fn staging_names(&self) -> Vec<String> {
        let mut names: Vec<_> = fs::read_dir(&self.staging)
            .expect("staging listing")
            .map(|entry| {
                entry
                    .expect("staging entry")
                    .file_name()
                    .to_string_lossy()
                    .into_owned()
            })
            .collect();
        names.sort();
        names
    }

    /// The pretend installed App must never be read, moved or replaced by
    /// preparation.
    fn assert_canary(&self) {
        assert_eq!(
            fs::read(self.canary.join("sentinel")).expect("canary sentinel"),
            b"untouched"
        );
        assert_eq!(
            fs::read(self.canary.join("Sluice.app").join("Info.plist")).expect("canary bundle"),
            b"installed canary"
        );
    }
}

fn decode(encoded: &str) -> Vec<u8> {
    STANDARD.decode(encoded).expect("fixture base64")
}

fn trusted_key() -> TrustedKey {
    TrustedKey::from_base64(PUBLIC_KEY_BASE64).expect("fixture trusted key")
}

/// The `.sig` asset is the outer base64 text, not the decoded minisign box.
fn signature_asset() -> Vec<u8> {
    SIGNATURE_BASE64.as_bytes().to_vec()
}

// --------------------------------------------------------------------------
// Offline transport with the pinned release shape
// --------------------------------------------------------------------------

struct Route {
    status: u16,
    content_type: Option<String>,
    body: Vec<u8>,
}

#[derive(Default)]
struct Fake {
    routes: RefCell<HashMap<String, Route>>,
    calls: RefCell<Vec<(String, Option<String>)>>,
}

impl Fake {
    fn json(&self, url: String, body: impl Into<Vec<u8>>) {
        self.insert(url, 200, Some("application/vnd.github+json"), body);
    }

    fn binary(&self, url: String, body: impl Into<Vec<u8>>) {
        self.insert(url, 200, Some("application/octet-stream"), body);
    }

    fn insert(
        &self,
        url: String,
        status: u16,
        content_type: Option<&str>,
        body: impl Into<Vec<u8>>,
    ) {
        self.routes.borrow_mut().insert(
            url,
            Route {
                status,
                content_type: content_type.map(str::to_owned),
                body: body.into(),
            },
        );
    }

    fn calls(&self) -> Vec<(String, Option<String>)> {
        self.calls.borrow().clone()
    }
}

impl Transport for &Fake {
    fn get(&self, request: &TransportRequest) -> Result<TransportResponse, TransportError> {
        self.calls.borrow_mut().push((
            request.url().to_owned(),
            request
                .authorization()
                .map(|value| value.header_value().to_owned()),
        ));
        let routes = self.routes.borrow();
        let route = routes.get(request.url()).ok_or(TransportError::Io)?;
        Ok(TransportResponse {
            status: route.status,
            location: None,
            content_type: route.content_type.clone(),
            body: ResponseBody::from_bytes(route.body.clone()),
        })
    }
}

struct Routes {
    fake: Fake,
}

fn token() -> Token {
    Token::new("synthetic-read-only-token").expect("fixture token")
}

fn hex(bytes: &[u8]) -> String {
    hash::sha256_bytes(bytes)
        .iter()
        .map(|byte| format!("{byte:02x}"))
        .collect()
}

fn asset(id: u64, name: &str, size: usize) -> serde_json::Value {
    json!({
        "id": id,
        "name": name,
        "size": size,
        "state": "uploaded",
    })
}

/// Serve one formal stable release shape. `archive_digest` overrides the
/// manifest digest only, so the downloader's own pinned-size/digest check can
/// be exercised without touching the signed archive.
fn routes(
    commit: &str,
    archive: Vec<u8>,
    signature: Vec<u8>,
    archive_digest: Option<&str>,
) -> Routes {
    let fake = Fake::default();
    let signature_name = format!("{ARCHIVE_NAME}.sig");
    let manifest = json!({
        "schema_version": 2,
        "version": VERSION,
        "marketing_version": "0.1",
        "commit": commit,
        "team_id": TEAM_ID,
        "dmg_filename": "Sluice-0.1.30-macos-arm64.dmg",
        "dmg_sha256": "0".repeat(64),
        "cloud_run_id": "123",
        "updater": {
            "filename": ARCHIVE_NAME,
            "sha256": archive_digest
                .map(str::to_owned)
                .unwrap_or_else(|| hex(&archive)),
            "size": archive.len(),
            "signature_filename": signature_name,
            "signature_sha256": hex(&signature),
            "platform": "darwin-aarch64",
        },
    })
    .to_string()
    .into_bytes();
    let release = json!({
        "id": RELEASE_ID,
        "tag_name": TAG,
        "name": "Sluice 0.1.30",
        "html_url": "https://example.invalid/release",
        "draft": false,
        "prerelease": false,
        "assets": [
            asset(MANIFEST_ID, "release-manifest.json", manifest.len()),
            asset(ARCHIVE_ID, ARCHIVE_NAME, archive.len()),
            asset(SIGNATURE_ID, &signature_name, signature.len()),
        ],
    })
    .to_string();

    fake.json(format!("{API}/releases/latest"), release.clone());
    fake.json(format!("{API}/releases/tags/{TAG}"), release);
    fake.json(
        format!("{API}/git/ref/tags/{TAG}"),
        json!({
            "ref": format!("refs/tags/{TAG}"),
            "object": {"type": "commit", "sha": commit},
        })
        .to_string(),
    );
    fake.binary(format!("{API}/releases/assets/{MANIFEST_ID}"), manifest);
    fake.binary(
        format!("{API}/releases/assets/{ARCHIVE_ID}"),
        archive.clone(),
    );
    fake.binary(
        format!("{API}/releases/assets/{SIGNATURE_ID}"),
        signature.clone(),
    );

    Routes { fake }
}

fn download(routes: &Routes, scratch: &Scratch) -> (ReleaseTarget, DownloadedUpdate) {
    let client = GitHub::new(&routes.fake, token(), Version::stable(29));
    let target = client.discover().expect("fixture release must discover");
    assert_eq!(target.archive().name(), ARCHIVE_NAME);
    let staging = File::open(&scratch.staging).expect("private download staging");
    let downloaded = client
        .download(&target, &staging)
        .expect("fixture assets must download");
    (target, downloaded)
}

// --------------------------------------------------------------------------
// Recording OS runner
// --------------------------------------------------------------------------

#[derive(Clone, Debug)]
struct Call {
    program: PathBuf,
    args: Vec<OsString>,
    #[allow(dead_code)]
    stdin: Option<Vec<u8>>,
}

type Handler = Box<dyn FnMut(&Call) -> Result<ToolOutput, BundleError>>;

struct FakeRunner {
    handler: RefCell<Handler>,
    calls: RefCell<Vec<Call>>,
}

impl FakeRunner {
    fn new(handler: Handler) -> Self {
        Self {
            handler: RefCell::new(handler),
            calls: RefCell::new(Vec::new()),
        }
    }

    fn calls(&self) -> Vec<Call> {
        self.calls.borrow().clone()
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

fn standard_runner() -> FakeRunner {
    FakeRunner::new(Box::new(|call| match call.program.to_str().unwrap_or("") {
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
                "CFBundleShortVersionString" => VERSION,
                "CFBundleVersion" => BUILD,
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
    }))
}

/// A minimal thin arm64 Mach-O with `LC_BUILD_VERSION` for macOS, matching the
/// shape the signed fixture App contains.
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

fn write_mode(path: &Path, contents: &[u8], mode: u32) {
    fs::write(path, contents).expect("fixture file");
    fs::set_permissions(path, Permissions::from_mode(mode)).expect("fixture file mode");
}

fn contains(haystack: &[u8], needle: &[u8]) -> bool {
    haystack
        .windows(needle.len())
        .any(|window| window == needle)
}

/// Answers native verification for both the installed old App and the staged
/// candidate. The old App is recognized by its sealed plist version, so the
/// fixture never signs anything.
fn install_runner() -> FakeRunner {
    FakeRunner::new(Box::new(|call| match call.program.to_str().unwrap_or("") {
        CODESIGN => Ok(ok(b"")),
        SYSPOLICY_CHECK => Ok(ok(br#"{"output": []}"#)),
        PLUTIL => {
            let key = call
                .args
                .get(1)
                .and_then(|value| value.to_str())
                .unwrap_or("");
            let old = call
                .stdin
                .as_deref()
                .is_some_and(|input| contains(input, b"<string>0.1.29</string>"));
            let value = match key {
                "CFBundleIdentifier" => BUNDLE_IDENTIFIER,
                "CFBundleExecutable" => GUI_EXECUTABLE,
                "CFBundlePackageType" => "APPL",
                "CFBundleShortVersionString" if old => OLD_VERSION,
                "CFBundleShortVersionString" => VERSION,
                "CFBundleVersion" if old => OLD_BUILD,
                "CFBundleVersion" => BUILD,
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
    }))
}

fn rejecting_codesign() -> FakeRunner {
    FakeRunner::new(Box::new(|call| {
        assert_eq!(call.program, Path::new(CODESIGN));
        Ok(ToolOutput {
            success: false,
            stdout: Vec::new(),
        })
    }))
}

fn corrupt_signature() -> Vec<u8> {
    let text = String::from_utf8(decode(SIGNATURE_BASE64)).expect("signature text");
    let mut lines: Vec<String> = text.lines().map(str::to_owned).collect();
    assert_eq!(lines.len(), 4, "fixture signature box shape");
    let mut signature_box = STANDARD.decode(&lines[1]).expect("signature box");
    signature_box[10] ^= 1;
    lines[1] = STANDARD.encode(signature_box);
    STANDARD.encode(lines.join("\n").as_bytes()).into_bytes()
}

fn prepare_error<T>(result: Result<T, PrepareError>) -> PrepareError {
    match result {
        Ok(_) => panic!("preparation must fail closed"),
        Err(error) => error,
    }
}

// --------------------------------------------------------------------------
// The one full preparation chain
// --------------------------------------------------------------------------

#[test]
fn prepares_the_downloaded_update_and_returns_verified_install_facts() {
    let scratch = Scratch::new();
    let routes = routes(COMMIT, decode(ARCHIVE_BASE64), signature_asset(), None);
    let (target, downloaded) = download(&routes, &scratch);
    let requests = routes.fake.calls();
    assert_eq!(requests.len(), 6, "three metadata and three asset reads");
    for (url, authorization) in requests {
        assert_eq!(
            authorization.as_deref(),
            Some("Bearer synthetic-read-only-token"),
            "{url}"
        );
        assert!(url.starts_with(API), "{url}");
    }
    let runner = standard_runner();

    let prepared =
        prepare_downloaded_update_with(downloaded, &scratch.staging, &trusted_key(), &runner)
            .expect("the signed fixture must prepare");

    assert_eq!(prepared.target(), &target);
    assert_eq!(prepared.target().release_id(), RELEASE_ID);
    assert_eq!(prepared.target().version().to_string(), VERSION);
    assert_eq!(prepared.target().commit(), COMMIT);
    assert_eq!(prepared.target().team_id(), TEAM_ID);
    assert_eq!(prepared.verified_app().bound().version(), VERSION);
    assert_eq!(prepared.verified_app().bound().commit(), COMMIT);
    assert_eq!(prepared.verified_app().bound().team_id(), TEAM_ID);
    assert_eq!(
        prepared.staged().bundle_path(),
        prepared.verified_app().app_path()
    );
    assert_eq!(prepared.core_binary_sha256(), CORE_SHA256);
    assert_eq!(prepared.core_build_id(), format!("{COMMIT}-{CORE_SHA256}"));
    assert_eq!(prepared.bundle_build(), BUILD);

    let names = scratch.staging_names();
    assert_eq!(names.len(), 1, "{names:?}");
    assert!(names[0].starts_with(".Sluice-update-"));
    assert_eq!(
        prepared.staged().staging_path(),
        scratch.staging.join(&names[0])
    );
    assert!(
        !scratch.staging.join("archive.part").exists(),
        "the downloader's archive name must already be unlinked"
    );
    scratch.assert_canary();

    let calls = runner.calls();
    assert_eq!(
        calls.len(),
        8,
        "codesign, distribution and six plutil values"
    );
    assert_eq!(calls[0].program, Path::new(CODESIGN));
    assert_eq!(calls[1].program, Path::new(SYSPOLICY_CHECK));
    let keys: Vec<_> = calls[2..]
        .iter()
        .map(|call| call.args[1].to_str().expect("plutil key"))
        .collect();
    assert_eq!(
        keys,
        vec![
            "CFBundleIdentifier",
            "CFBundleExecutable",
            "CFBundlePackageType",
            "CFBundleShortVersionString",
            "CFBundleVersion",
            "LSMinimumSystemVersion",
        ]
    );

    let staging_path = prepared.staged().staging_path().to_path_buf();
    drop(prepared);
    assert!(!staging_path.exists());
    assert!(scratch.staging_names().is_empty());
    scratch.assert_canary();
}

#[test]
fn prepared_parts_keep_the_private_staging_owner_for_the_exchange() {
    let scratch = Scratch::new();
    let routes = routes(COMMIT, decode(ARCHIVE_BASE64), signature_asset(), None);
    let (target, downloaded) = download(&routes, &scratch);
    let prepared = prepare_downloaded_update_with(
        downloaded,
        &scratch.staging,
        &trusted_key(),
        &standard_runner(),
    )
    .expect("the signed fixture must prepare");

    let (staged, app, prepared_target) = prepared.into_parts();
    assert_eq!(prepared_target, target);
    assert_eq!(staged.bundle_path(), app.app_path());
    let (staging, bundle_path) = staged.into_parts();
    assert_eq!(bundle_path, app.app_path());
    assert!(bundle_path.join("Contents/Info.plist").is_file());
    fs::remove_dir_all(&staging).expect("remove kept staging");
    assert!(scratch.staging_names().is_empty());
    scratch.assert_canary();
}

#[test]
fn production_entry_rejects_a_fixture_signature_before_extraction() {
    let scratch = Scratch::new();
    let routes = routes(COMMIT, decode(ARCHIVE_BASE64), signature_asset(), None);
    let (_, downloaded) = download(&routes, &scratch);

    // The checked-in resource pins the release signing key, which did not sign
    // this disposable fixture archive. The production entry must reject it at
    // the signature boundary instead of trusting the fixture or reaching the
    // extractor; the read-only parent would fail differently if it did.
    let error = prepare_error(prepare_downloaded_update(downloaded, &scratch.readonly));
    assert!(
        matches!(
            error,
            PrepareError::Signature(signature) if signature.code() == Code::SignatureInvalid
        ),
        "the provisioned production pin must reject the fixture signature, got {error}"
    );
    assert_eq!(
        error.to_string(),
        "SignatureInvalid: artifact signature does not verify"
    );
    assert_eq!(
        fs::read_dir(&scratch.readonly)
            .expect("read-only listing")
            .count(),
        0,
        "the production entry must fail before it can create staging"
    );
    assert!(scratch.staging_names().is_empty());
    scratch.assert_canary();
}

#[test]
fn archive_digest_mismatch_stops_before_a_downloaded_update_exists() {
    let scratch = Scratch::new();
    let wrong_digest = "0".repeat(64);
    let routes = routes(
        COMMIT,
        decode(ARCHIVE_BASE64),
        signature_asset(),
        Some(&wrong_digest),
    );
    let client = GitHub::new(&routes.fake, token(), Version::stable(29));
    let target = client.discover().expect("fixture release must discover");
    let staging = File::open(&scratch.staging).expect("private download staging");

    let error = match client.download(&target, &staging) {
        Ok(_) => panic!("a mismatched archive digest must not download"),
        Err(error) => error,
    };
    assert_eq!(error.code(), Code::BundleMismatch);
    assert_eq!(
        error.detail(),
        "archive digest does not match the release manifest"
    );
    assert!(scratch.staging_names().is_empty());
    scratch.assert_canary();
}

#[test]
fn corrupt_signature_fails_before_the_extractor_can_create_staging() {
    let scratch = Scratch::new();
    let routes = routes(COMMIT, decode(ARCHIVE_BASE64), corrupt_signature(), None);
    let (_, downloaded) = download(&routes, &scratch);
    let runner = standard_runner();

    // A read-only parent makes any accidental extraction fail differently, so
    // the exact signature error proves the descriptor never reached it.
    let error = prepare_error(prepare_downloaded_update_with(
        downloaded,
        &scratch.readonly,
        &trusted_key(),
        &runner,
    ));
    assert!(matches!(error, PrepareError::Signature(_)), "{error}");
    assert_eq!(error.code(), Code::SignatureInvalid);
    assert!(
        runner.calls().is_empty(),
        "no OS tool may inspect unsigned bytes"
    );
    assert!(scratch.staging_names().is_empty());
    assert_eq!(
        fs::read_dir(&scratch.readonly)
            .expect("read-only listing")
            .count(),
        0
    );
    scratch.assert_canary();
}

#[test]
fn target_commit_mismatch_discards_the_verified_staging_tree() {
    let scratch = Scratch::new();
    let routes = routes(
        OTHER_COMMIT,
        decode(ARCHIVE_BASE64),
        signature_asset(),
        None,
    );
    let (target, downloaded) = download(&routes, &scratch);
    assert_eq!(target.commit(), OTHER_COMMIT);
    let runner = standard_runner();

    let error = prepare_error(prepare_downloaded_update_with(
        downloaded,
        &scratch.staging,
        &trusted_key(),
        &runner,
    ));
    assert!(matches!(error, PrepareError::Bundle(_)), "{error}");
    assert_eq!(error.code(), Code::BundleMismatch);
    assert!(
        !runner.calls().is_empty(),
        "the staged bundle must be inspected before the target binding rejects it"
    );
    assert!(
        scratch.staging_names().is_empty(),
        "a rejected candidate must leave no private staging tree"
    );
    scratch.assert_canary();
}

#[test]
fn apple_identity_failure_stops_before_bundle_facts_and_leaves_no_staging() {
    let scratch = Scratch::new();
    let routes = routes(COMMIT, decode(ARCHIVE_BASE64), signature_asset(), None);
    let (_, downloaded) = download(&routes, &scratch);
    let runner = rejecting_codesign();

    let error = prepare_error(prepare_downloaded_update_with(
        downloaded,
        &scratch.staging,
        &trusted_key(),
        &runner,
    ));
    assert!(matches!(error, PrepareError::Bundle(_)), "{error}");
    assert_eq!(error.code(), Code::SignatureInvalid);
    let calls = runner.calls();
    assert_eq!(
        calls.len(),
        1,
        "no bundle member is trusted after a failed signer"
    );
    assert_eq!(calls[0].program, Path::new(CODESIGN));
    assert!(scratch.staging_names().is_empty());
    scratch.assert_canary();
}

// --------------------------------------------------------------------------
// The prepared compatibility chain into the typed native install entry
// --------------------------------------------------------------------------

fn prepare_fixture(
    scratch: &Scratch,
    runner: &FakeRunner,
) -> (ReleaseTarget, prepare::PreparedUpdate) {
    let routes = routes(COMMIT, decode(ARCHIVE_BASE64), signature_asset(), None);
    let (target, downloaded) = download(&routes, scratch);
    let prepared =
        prepare_downloaded_update_with(downloaded, &scratch.staging, &trusted_key(), runner)
            .expect("the signed fixture must prepare");
    (target, prepared)
}

fn old_identity(core_sha256: &str) -> ExpectedInstalled<'_> {
    ExpectedInstalled::new(OLD_VERSION, OLD_COMMIT, OLD_BUILD, core_sha256)
        .expect("fixture old identity")
}

#[test]
fn the_prepared_update_installs_through_the_typed_entry_and_keeps_the_old_backup() {
    let scratch = Scratch::new();
    let old_core_sha256 = scratch.install_old_app(OLD_VERSION, OLD_BUILD, OLD_COMMIT, &macho());
    let runner = install_runner();
    let (target, prepared) = prepare_fixture(&scratch, &runner);
    let staging_path = prepared.staged().staging_path().to_path_buf();
    let expected = old_identity(&old_core_sha256);

    let installed = install::install_prepared_update_with(
        prepared,
        InstallLocation::User,
        &expected,
        &scratch.home,
        &runner,
        |_, _| Ok(()),
    )
    .expect("the prepared update installs through the typed entry");

    assert_eq!(installed.receipt().location, InstallLocation::User);
    assert_eq!(installed.receipt().installed, OsString::from("Sluice.app"));
    assert_eq!(installed.receipt().staged, OsString::from("Sluice.app"));
    assert_eq!(installed.old_app().bound().version(), OLD_VERSION);
    assert_eq!(
        installed.old_app().bound().core().binary_sha256(),
        old_core_sha256
    );
    assert_eq!(installed.new_app().bound().version(), VERSION);
    assert_eq!(
        installed.new_app().bound().core().binary_sha256(),
        CORE_SHA256
    );
    assert_eq!(
        installed.new_app().bound().core().build_id(),
        format!("{COMMIT}-{CORE_SHA256}")
    );
    assert_eq!(installed.target(), &target);
    assert_eq!(installed.staging_path(), staging_path);
    assert!(installed.backup_path().starts_with(&staging_path));

    // The kept backup is still the verifiable old App; the installed name is
    // the prepared candidate. Nothing was read from the real /Applications.
    let backup = bundle::inspect_installed_app_with_runner(&installed.backup_path(), &runner)
        .expect("the backup is the moved-aside old App");
    assert_eq!(backup.version(), OLD_VERSION);
    assert_eq!(backup.core().binary_sha256(), old_core_sha256);
    let live = bundle::inspect_installed_app_with_runner(&scratch.installed_app(), &runner)
        .expect("the installed name holds the candidate");
    assert_eq!(live.version(), VERSION);

    let backup_path = installed.backup_path();
    drop(installed);
    assert!(
        backup_path.is_dir(),
        "dropping the result must not delete the old App backup"
    );
    scratch.assert_canary();
}

#[test]
fn a_post_exchange_sync_failure_still_preserves_the_old_app_backup() {
    let scratch = Scratch::new();
    let old_core_sha256 = scratch.install_old_app(OLD_VERSION, OLD_BUILD, OLD_COMMIT, &macho());
    let runner = install_runner();
    let (_, prepared) = prepare_fixture(&scratch, &runner);
    let staging_path = prepared.staged().staging_path().to_path_buf();
    let expected = old_identity(&old_core_sha256);

    let error = install::install_prepared_update_with(
        prepared,
        InstallLocation::User,
        &expected,
        &scratch.home,
        &runner,
        |_, _| Err(io::Error::other("injected sync failure")),
    )
    .expect_err("a post-exchange sync failure is reported");
    assert_eq!(error.code(), Code::Io);
    assert_eq!(error.state(), Some(install::SwapState::Applied));
    assert!(
        !error.may_discard_staging(),
        "an applied exchange must never allow eager staging cleanup"
    );
    assert_eq!(error.staging_path(), Some(staging_path.as_path()));
    let InstallError::Exchange { failure, staging } = error else {
        panic!("expected the exchange failure shape");
    };
    assert_eq!(failure.kind, install::SwapFailureKind::SyncFailed);
    assert_eq!(failure.state, install::SwapState::Applied);
    assert_eq!(staging, staging_path);

    // The exchange happened: B is installed and A is preserved under the kept
    // staging name, even though the parents could not be synced.
    let backup = bundle::inspect_installed_app_with_runner(&staging.join("Sluice.app"), &runner)
        .expect("the old App is preserved");
    assert_eq!(backup.version(), OLD_VERSION);
    assert_eq!(backup.core().binary_sha256(), old_core_sha256);
    let live = bundle::inspect_installed_app_with_runner(&scratch.installed_app(), &runner)
        .expect("the installed name holds the candidate");
    assert_eq!(live.version(), VERSION);
    scratch.assert_canary();
}

#[test]
fn a_staged_tree_changed_after_preparation_is_refused_before_the_swap() {
    let scratch = Scratch::new();
    let old_core_sha256 = scratch.install_old_app(OLD_VERSION, OLD_BUILD, OLD_COMMIT, &macho());
    let runner = install_runner();
    let (_, prepared) = prepare_fixture(&scratch, &runner);
    let staged_core = prepared
        .staged()
        .bundle_path()
        .join("Contents/MacOS/sluice");
    let mut bytes = fs::read(&staged_core).expect("staged Core");
    bytes.push(0);
    fs::write(&staged_core, bytes).expect("tampered staged Core");

    let error = install::install_prepared_update_with(
        prepared,
        InstallLocation::User,
        &old_identity(&old_core_sha256),
        &scratch.home,
        &runner,
        |_, _| Ok(()),
    )
    .expect_err("a changed staged tree is refused");
    let InstallError::Staged(bundle_error) = error else {
        panic!("expected staged re-verification to fail");
    };
    assert_eq!(bundle_error.code(), Code::BinaryDigestMismatch);

    // Nothing was exchanged, the old App is untouched, and the rejected
    // candidate's private staging tree was dropped with the prepared value.
    let old = bundle::inspect_installed_app_with_runner(&scratch.installed_app(), &runner)
        .expect("the installed old App is untouched");
    assert_eq!(old.version(), OLD_VERSION);
    assert_eq!(old.core().binary_sha256(), old_core_sha256);
    assert!(scratch.staging_names().is_empty());
    scratch.assert_canary();
}

#[test]
fn a_same_inode_rebuild_with_matching_sealed_fields_is_refused() {
    let scratch = Scratch::new();
    let old_core = scratch.install_old_app(OLD_VERSION, OLD_BUILD, OLD_COMMIT, &macho());
    let runner = install_runner();
    let (_, prepared) = prepare_fixture(&scratch, &runner);
    let app = prepared.staged().bundle_path();
    let gui = app.join(bundle::GUI_PATH);
    let mut rebuild = fs::read(&gui).unwrap();
    rebuild[48] ^= 1; // Change the Mach-O SDK patch without changing the file size.
    fs::write(gui, rebuild).unwrap();

    // B independently passes the synthetic Apple and sealed-field checks.
    let rebuilt = bundle::inspect_staged_app_with_runner(app, &runner).unwrap();
    assert_eq!(rebuilt.app_node(), prepared.verified_app().app_node());
    assert_eq!(rebuilt.version(), VERSION);
    assert_eq!(rebuilt.commit(), COMMIT);
    assert_eq!(rebuilt.bundle_build(), BUILD);
    assert_eq!(rebuilt.core().binary_sha256(), CORE_SHA256);
    assert_prepared_candidate_refused(prepared, &scratch, &runner, &old_core);
}

#[test]
fn identical_candidate_bytes_in_a_replacement_directory_are_refused() {
    for replace_app in [false, true] {
        let scratch = Scratch::new();
        let old_core = scratch.install_old_app(OLD_VERSION, OLD_BUILD, OLD_COMMIT, &macho());
        let runner = install_runner();
        let (_, prepared) = prepare_fixture(&scratch, &runner);
        let staging = prepared.staged().staging_path().to_path_buf();
        let app = prepared.staged().bundle_path();
        if replace_app {
            let (_, identical) = prepare_fixture(&scratch, &runner);
            fs::rename(app, scratch.base.join("original-app")).unwrap();
            fs::rename(identical.staged().bundle_path(), app).unwrap();
        } else {
            // Replace only the staging container, keeping the prepared App inode.
            let moved = scratch.base.join("original-staging");
            fs::rename(&staging, &moved).unwrap();
            fs::create_dir(&staging).unwrap();
            fs::set_permissions(&staging, Permissions::from_mode(0o700)).unwrap();
            fs::rename(moved.join(bundle::BUNDLE_NAME), app).unwrap();
        }
        assert_prepared_candidate_refused(prepared, &scratch, &runner, &old_core);
        if !replace_app {
            assert!(staging.join(bundle::BUNDLE_NAME).is_dir());
        }
    }
}

fn assert_prepared_candidate_refused(
    prepared: prepare::PreparedUpdate,
    scratch: &Scratch,
    runner: &FakeRunner,
    old_core: &str,
) {
    let error = install::install_prepared_update_with(
        prepared,
        InstallLocation::User,
        &old_identity(old_core),
        &scratch.home,
        runner,
        |_, _| Ok(()),
    )
    .expect_err("only the exact prepared App and directories may be exchanged");
    assert!(matches!(error, InstallError::Changed), "{error:?}");
    let old = bundle::inspect_installed_app_with_runner(&scratch.installed_app(), runner).unwrap();
    assert_eq!(old.version(), OLD_VERSION);
    scratch.assert_canary();
}

#[test]
fn the_typed_entry_refuses_a_wrong_old_app_identity() {
    let scratch = Scratch::new();
    let old_core_sha256 = scratch.install_old_app(OLD_VERSION, OLD_BUILD, OLD_COMMIT, &macho());
    let runner = install_runner();
    let (_, prepared) = prepare_fixture(&scratch, &runner);
    let wrong = ExpectedInstalled::new(OLD_VERSION, OLD_COMMIT, "48", &old_core_sha256)
        .expect("fixture identity");

    let error = install::install_prepared_update_with(
        prepared,
        InstallLocation::User,
        &wrong,
        &scratch.home,
        &runner,
        |_, _| Ok(()),
    )
    .expect_err("a rebuilt old App is refused");
    let InstallError::Installed(bundle_error) = error else {
        panic!("expected the installed App check to fail");
    };
    assert_eq!(bundle_error.code(), Code::BundleMismatch);
    assert!(
        fs::read_to_string(scratch.installed_app().join("Contents/Info.plist"))
            .expect("old Info.plist")
            .contains(OLD_VERSION)
    );
    assert!(scratch.staging_names().is_empty());
    scratch.assert_canary();
}

#[test]
fn the_typed_entry_refuses_an_old_app_that_fails_the_apple_requirement() {
    let scratch = Scratch::new();
    scratch.install_old_app(OLD_VERSION, OLD_BUILD, OLD_COMMIT, &macho());
    let preparing = install_runner();
    let (_, prepared) = prepare_fixture(&scratch, &preparing);
    let old_core_sha256 = hex(&macho());

    let error = install::install_prepared_update_with(
        prepared,
        InstallLocation::User,
        &old_identity(&old_core_sha256),
        &scratch.home,
        &rejecting_codesign(),
        |_, _| Ok(()),
    )
    .expect_err("an unauthenticated old App is never replaced");
    let InstallError::Installed(bundle_error) = error else {
        panic!("expected the installed App check to fail");
    };
    assert_eq!(bundle_error.code(), Code::SignatureInvalid);
    assert!(
        fs::read_to_string(scratch.installed_app().join("Contents/Info.plist"))
            .expect("old Info.plist")
            .contains(OLD_VERSION)
    );
    assert!(scratch.staging_names().is_empty());
    scratch.assert_canary();
}

#[test]
fn the_typed_entry_refuses_a_release_that_is_not_a_strict_upgrade() {
    let scratch = Scratch::new();
    let old_core_sha256 = scratch.install_old_app(VERSION, BUILD, COMMIT, &macho());
    let runner = install_runner();
    let (_, prepared) = prepare_fixture(&scratch, &runner);
    let expected =
        ExpectedInstalled::new(VERSION, COMMIT, BUILD, &old_core_sha256).expect("fixture identity");

    let error = install::install_prepared_update_with(
        prepared,
        InstallLocation::User,
        &expected,
        &scratch.home,
        &runner,
        |_, _| Ok(()),
    )
    .expect_err("a same-version release is not an upgrade");
    assert!(matches!(error, InstallError::NotAnUpgrade));
    // A pre-exchange refusal already dropped the private staging tree; there is
    // no backup and nothing for a caller to clean up.
    assert!(error.staging_path().is_none());
    assert!(!error.may_discard_staging());
    assert!(
        fs::read_to_string(scratch.installed_app().join("Contents/Info.plist"))
            .expect("old Info.plist")
            .contains(VERSION)
    );
    assert!(scratch.staging_names().is_empty());
    scratch.assert_canary();
}

#[test]
fn the_typed_entry_refuses_an_install_location_it_cannot_observe() {
    let scratch = Scratch::new();
    let old_core_sha256 = scratch.install_old_app(OLD_VERSION, OLD_BUILD, OLD_COMMIT, &macho());
    let runner = install_runner();
    let (_, prepared) = prepare_fixture(&scratch, &runner);
    let missing_home = scratch.base.join("missing-home");
    fs::create_dir(&missing_home).expect("missing home fixture");
    fs::set_permissions(&missing_home, Permissions::from_mode(0o700)).expect("missing home mode");

    let error = install::install_prepared_update_with(
        prepared,
        InstallLocation::User,
        &old_identity(&old_core_sha256),
        &missing_home,
        &runner,
        |_, _| Ok(()),
    )
    .expect_err("an unobservable install location is refused");
    assert!(matches!(error, InstallError::Pins(_)));
    assert!(scratch.installed_app().is_dir());
    assert!(scratch.staging_names().is_empty());
    scratch.assert_canary();
}

#[test]
fn the_production_entry_refuses_to_run_outside_the_installed_app_bundle() {
    // This test process is not `/Applications/Sluice.app/Contents/MacOS/
    // sluice-gui` nor the same path under the account home, so the
    // production entry must stop before opening, verifying or exchanging
    // anything. That is the property that keeps the real exchange unreachable
    // from an arbitrary caller.
    let scratch = Scratch::new();
    let old_core_sha256 = scratch.install_old_app(OLD_VERSION, OLD_BUILD, OLD_COMMIT, &macho());
    let runner = install_runner();
    let (_, prepared) = prepare_fixture(&scratch, &runner);

    let error = install::install_prepared_update(prepared, &old_identity(&old_core_sha256))
        .expect_err("a non-App process cannot install");
    assert!(matches!(error, InstallError::LocationUnsupported));
    assert!(error.staging_path().is_none());
    assert!(scratch.installed_app().is_dir());
    assert!(
        fs::read_to_string(scratch.installed_app().join("Contents/Info.plist"))
            .expect("old Info.plist")
            .contains(OLD_VERSION)
    );
    assert!(scratch.staging_names().is_empty());
    scratch.assert_canary();
}
