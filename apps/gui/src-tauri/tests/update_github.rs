#![cfg(target_os = "macos")]

//! Offline fixture tests for stable-release discovery and pinned asset
//! download. No external network, real token, App, Keychain or user state is used. The
//! transport double records every request so authorization and redirect rules
//! are asserted from observed calls rather than from implementation details.

#[path = "../src/error.rs"]
mod error;
#[path = "../src/manager/hash.rs"]
pub(crate) mod hash;
mod manager {
    pub(crate) use crate::hash;
}
#[path = "../src/update/github.rs"]
mod github;
#[path = "../src/update/signature.rs"]
#[allow(dead_code)]
mod signature;

use base64::{engine::general_purpose::STANDARD, Engine};
use error::Code;
use github::{
    Accept, DownloadedUpdate, GitHub, ReleaseTarget, ReqwestTransport, ResponseBody, Token,
    Transport, TransportError, TransportRequest, TransportResponse, UpdateError, Version,
};
use serde_json::{json, Value};
use std::{
    cell::RefCell,
    collections::{HashMap, VecDeque},
    fs::{self, File},
    io::{self, Read, Write},
    net::{TcpListener, TcpStream},
    os::unix::fs::{MetadataExt, PermissionsExt},
    process::Command,
    sync::{
        atomic::{AtomicUsize, Ordering},
        Arc,
    },
    thread,
    time::Duration,
};

const API: &str = "https://api.github.com/repos/bigtomcat6/sluice";
const TEAM_ID: &str = "XD63JV858G";
const CDN: &str = "https://release-assets.githubusercontent.com/github-production/release-assets/1?token=synthetic";
const JSON_CONTENT_TYPE: &str = "application/vnd.github+json; charset=utf-8";
const BINARY_CONTENT_TYPE: &str = "application/octet-stream";

type Mutation = Box<dyn FnOnce(&mut Value)>;

enum Body {
    Bytes(Vec<u8>),
    Stream(Box<dyn Fn() -> ResponseBody>),
    Sequence(RefCell<VecDeque<Vec<u8>>>),
}

struct Route {
    status: u16,
    location: Option<String>,
    content_type: Option<String>,
    body: Body,
}

#[derive(Clone, Debug)]
struct Recorded {
    url: String,
    authorization: Option<String>,
    accept: Accept,
    user_agent: Option<&'static str>,
    timeout: Duration,
}

#[derive(Default)]
struct Fake {
    routes: RefCell<HashMap<String, Route>>,
    calls: RefCell<Vec<Recorded>>,
}

impl Fake {
    fn new() -> Self {
        Self::default()
    }

    fn insert(&self, url: impl Into<String>, route: Route) {
        self.routes.borrow_mut().insert(url.into(), route);
    }

    /// A binary asset response. Metadata uses `add_json` so negative JSON
    /// fixtures reach the strict parser instead of the content-type gate.
    fn add(&self, url: impl Into<String>, status: u16, body: impl Into<Vec<u8>>) {
        self.insert(
            url,
            Route {
                status,
                location: None,
                content_type: Some(BINARY_CONTENT_TYPE.to_owned()),
                body: Body::Bytes(body.into()),
            },
        );
    }

    fn add_json(&self, url: impl Into<String>, status: u16, body: impl Into<Vec<u8>>) {
        self.insert(
            url,
            Route {
                status,
                location: None,
                content_type: Some(JSON_CONTENT_TYPE.to_owned()),
                body: Body::Bytes(body.into()),
            },
        );
    }

    fn add_typed(
        &self,
        url: impl Into<String>,
        status: u16,
        content_type: Option<&str>,
        body: impl Into<Vec<u8>>,
    ) {
        self.insert(
            url,
            Route {
                status,
                location: None,
                content_type: content_type.map(str::to_owned),
                body: Body::Bytes(body.into()),
            },
        );
    }

    fn add_stream(
        &self,
        url: impl Into<String>,
        content_type: &str,
        body: impl Fn() -> ResponseBody + 'static,
    ) {
        self.insert(
            url,
            Route {
                status: 200,
                location: None,
                content_type: Some(content_type.to_owned()),
                body: Body::Stream(Box::new(body)),
            },
        );
    }

    /// A metadata route whose body changes on each request; the last body is
    /// repeated. Used to observe the final stable-pointer recheck.
    fn sequence(&self, url: impl Into<String>, bodies: Vec<impl Into<Vec<u8>>>) {
        self.insert(
            url,
            Route {
                status: 200,
                location: None,
                content_type: Some(JSON_CONTENT_TYPE.to_owned()),
                body: Body::Sequence(RefCell::new(bodies.into_iter().map(Into::into).collect())),
            },
        );
    }

    fn redirect(&self, url: impl Into<String>, location: impl Into<String>) {
        self.insert(
            url,
            Route {
                status: 302,
                location: Some(location.into()),
                content_type: None,
                body: Body::Bytes(Vec::new()),
            },
        );
    }

    fn status(&self, url: impl Into<String>, status: u16) {
        self.insert(
            url,
            Route {
                status,
                location: None,
                content_type: None,
                body: Body::Bytes(Vec::new()),
            },
        );
    }

    fn calls(&self) -> Vec<Recorded> {
        self.calls.borrow().clone()
    }

    fn clear_calls(&self) {
        self.calls.borrow_mut().clear();
    }
}

impl Transport for Fake {
    fn get(&self, request: &TransportRequest) -> Result<TransportResponse, TransportError> {
        self.calls.borrow_mut().push(Recorded {
            url: request.url().to_owned(),
            authorization: request
                .authorization()
                .map(|value| value.header_value().to_owned()),
            accept: request.accept(),
            user_agent: request.user_agent(),
            timeout: request.timeout(),
        });
        let mut routes = self.routes.borrow_mut();
        let route = routes.get_mut(request.url()).ok_or(TransportError::Io)?;
        let body = match &mut route.body {
            Body::Bytes(bytes) => ResponseBody::from_bytes(bytes.clone()),
            Body::Stream(factory) => factory(),
            Body::Sequence(bodies) => {
                let mut queue = bodies.borrow_mut();
                let next = queue
                    .pop_front()
                    .unwrap_or_else(|| queue.back().cloned().unwrap_or_default());
                ResponseBody::from_bytes(next)
            }
        };
        Ok(TransportResponse {
            status: route.status,
            location: route.location.clone(),
            content_type: route.content_type.clone(),
            body,
        })
    }
}

impl Transport for &Fake {
    fn get(&self, request: &TransportRequest) -> Result<TransportResponse, TransportError> {
        (**self).get(request)
    }
}

struct Failing(TransportError);

impl Transport for Failing {
    fn get(&self, _request: &TransportRequest) -> Result<TransportResponse, TransportError> {
        Err(self.0)
    }
}

fn token() -> Token {
    Token::new("synthetic-read-only-token").unwrap()
}

fn client(fake: &Fake, installed: u64) -> GitHub<&Fake> {
    GitHub::new(fake, token(), Version::stable(installed))
}

fn private_staging() -> tempfile::TempDir {
    tempfile::Builder::new()
        .permissions(fs::Permissions::from_mode(0o700))
        .tempdir()
        .unwrap()
}

fn download(
    github: &GitHub<&Fake>,
    target: &ReleaseTarget,
) -> Result<DownloadedUpdate, UpdateError> {
    let staging = private_staging();
    github.download(target, &File::open(staging.path()).unwrap())
}

fn hex(bytes: &[u8]) -> String {
    manager::hash::sha256_bytes(bytes)
        .iter()
        .map(|byte| format!("{byte:02x}"))
        .collect()
}

fn asset(id: u64, name: &str, size: u64) -> Value {
    json!({
        "id": id,
        "name": name,
        "size": size,
        "state": "uploaded",
        "content_type": "application/octet-stream",
    })
}

struct Fixture {
    version: String,
    tag: String,
    commit: String,
    release_id: u64,
    manifest_id: u64,
    archive_id: u64,
    signature_id: u64,
    archive_name: String,
    dmg_name: String,
    manifest: Vec<u8>,
    archive: Vec<u8>,
    signature: Vec<u8>,
    release: Value,
}

/// The v2 release has exactly five assets: DMG, DMG sidecar, manifest, app
/// archive and signature. Discovery must pin only the last three and leave the
/// others alone.
fn make_fixture(patch: u64) -> Fixture {
    let version = format!("0.1.{patch}");
    let tag = format!("v{version}");
    let commit = format!("{:040x}", 0xabc000 + patch);
    let release_id = 10_000 + patch;
    let manifest_id = 20_000 + patch;
    let archive_id = 30_000 + patch;
    let signature_id = 40_000 + patch;
    let dmg_id = 50_000 + patch;
    let sidecar_id = 60_000 + patch;
    let dmg_name = format!("Sluice-{version}-macos-arm64.dmg");
    let dmg = format!("dmg-bytes-{version}").into_bytes();
    let sidecar = format!("{}  {dmg_name}\n", "0".repeat(64)).into_bytes();
    let mut archive = vec![0x1f, 0x8b, 8, 0];
    archive.extend_from_slice(format!("archive-bytes-{version}").as_bytes());
    let signature = STANDARD
        .encode(
            format!(
                "untrusted comment: signature from tauri secret key\n{}\n\
                 trusted comment: timestamp:0\tfile:placeholder\tversion:{version}\n{}\n",
                "A".repeat(56),
                "B".repeat(56)
            )
            .as_bytes(),
        )
        .into_bytes();
    let archive_name = format!("Sluice-{version}-macos-arm64.app.tar.gz");
    let manifest = json!({
        "schema_version": 2,
        "version": version,
        "marketing_version": "0.1",
        "commit": commit,
        "team_id": TEAM_ID,
        "dmg_filename": dmg_name,
        "dmg_sha256": hex(&dmg),
        "cloud_run_id": "123",
        "updater": {
            "filename": archive_name,
            "sha256": hex(&archive),
            "size": archive.len(),
            "signature_filename": format!("{archive_name}.sig"),
            "signature_sha256": hex(&signature),
            "platform": "darwin-aarch64",
        },
    })
    .to_string()
    .into_bytes();
    let release = json!({
        "id": release_id,
        "tag_name": tag,
        "name": format!("Sluice {version}"),
        "html_url": "https://example.invalid/release",
        "draft": false,
        "prerelease": false,
        "assets": [
            asset(manifest_id, "release-manifest.json", manifest.len() as u64),
            asset(archive_id, &archive_name, archive.len() as u64),
            asset(
                signature_id,
                &format!("{archive_name}.sig"),
                signature.len() as u64,
            ),
            asset(dmg_id, &dmg_name, dmg.len() as u64),
            asset(sidecar_id, &format!("{dmg_name}.sha256"), sidecar.len() as u64),
        ],
    });
    Fixture {
        version,
        tag,
        commit,
        release_id,
        manifest_id,
        archive_id,
        signature_id,
        archive_name,
        dmg_name,
        manifest,
        archive,
        signature,
        release,
    }
}

impl Fixture {
    fn install(&self, fake: &Fake) {
        fake.add_json(
            format!("{API}/releases/latest"),
            200,
            self.release.to_string(),
        );
        fake.add_json(
            format!("{API}/releases/tags/{}", self.tag),
            200,
            self.release.to_string(),
        );
        fake.add_json(
            format!("{API}/git/ref/tags/{}", self.tag),
            200,
            json!({
                "ref": format!("refs/tags/{}", self.tag),
                "object": { "type": "commit", "sha": self.commit },
            })
            .to_string(),
        );
        fake.add(
            format!("{API}/releases/assets/{}", self.manifest_id),
            200,
            self.manifest.clone(),
        );
        fake.add(
            format!("{API}/releases/assets/{}", self.archive_id),
            200,
            self.archive.clone(),
        );
        fake.add(
            format!("{API}/releases/assets/{}", self.signature_id),
            200,
            self.signature.clone(),
        );
    }

    /// Replace the archive bytes and keep the manifest and release asset size
    /// consistent, so tests can exercise byte framing instead of the digest.
    fn set_archive(&mut self, archive: Vec<u8>) {
        let mut manifest: Value = serde_json::from_slice(&self.manifest).unwrap();
        manifest["updater"]["sha256"] = hex(&archive).into();
        manifest["updater"]["size"] = archive.len().into();
        self.manifest = manifest.to_string().into_bytes();
        self.update_asset_size("release-manifest.json", self.manifest.len() as u64);
        self.update_asset_size(&self.archive_name.clone(), archive.len() as u64);
        self.archive = archive;
    }

    fn set_signature(&mut self, signature: Vec<u8>) {
        let mut manifest: Value = serde_json::from_slice(&self.manifest).unwrap();
        manifest["updater"]["signature_sha256"] = hex(&signature).into();
        self.manifest = manifest.to_string().into_bytes();
        self.update_asset_size("release-manifest.json", self.manifest.len() as u64);
        let name = format!("{}.sig", self.archive_name);
        self.update_asset_size(&name, signature.len() as u64);
        self.signature = signature;
    }

    fn update_asset_size(&mut self, name: &str, size: u64) {
        let entry = self.release["assets"]
            .as_array_mut()
            .unwrap()
            .iter_mut()
            .find(|asset| asset["name"].as_str() == Some(name))
            .unwrap();
        entry["size"] = size.into();
    }

    fn release_body(&self, mutate: impl FnOnce(&mut Value)) -> String {
        let mut release = self.release.clone();
        mutate(&mut release);
        release.to_string()
    }

    fn latest_url(&self) -> String {
        format!("{API}/releases/latest")
    }

    fn tag_url(&self) -> String {
        format!("{API}/releases/tags/{}", self.tag)
    }

    fn tag_ref_url(&self) -> String {
        format!("{API}/git/ref/tags/{}", self.tag)
    }

    fn manifest_url(&self) -> String {
        format!("{API}/releases/assets/{}", self.manifest_id)
    }

    fn archive_url(&self) -> String {
        format!("{API}/releases/assets/{}", self.archive_id)
    }

    fn signature_url(&self) -> String {
        format!("{API}/releases/assets/{}", self.signature_id)
    }
}

fn discovered(fixture: &Fixture) -> (Fake, ReleaseTarget) {
    let fake = Fake::new();
    fixture.install(&fake);
    let target = client(&fake, 0).discover().unwrap();
    (fake, target)
}

fn error_of<T>(result: Result<T, UpdateError>) -> UpdateError {
    match result {
        Ok(_) => panic!("expected an update error"),
        Err(error) => error,
    }
}

fn assert_error<T>(result: Result<T, UpdateError>, code: Code) {
    let error = error_of(result);
    assert_eq!(error.code(), code, "{error}");
}

fn manifest_error(fixture: &Fixture, mutate: impl FnOnce(&mut Value)) -> UpdateError {
    let fake = Fake::new();
    fixture.install(&fake);
    let mut manifest: Value = serde_json::from_slice(&fixture.manifest).unwrap();
    mutate(&mut manifest);
    fake.add(fixture.manifest_url(), 200, manifest.to_string());
    error_of(client(&fake, 0).discover())
}

#[test]
fn discovers_and_downloads_only_the_pinned_assets_with_api_authorization() {
    let fixture = make_fixture(21);
    let fake = Fake::new();
    fixture.install(&fake);
    let github = client(&fake, 0);

    let target = github.discover().unwrap();
    assert_eq!(target.release_id(), fixture.release_id);
    assert_eq!(target.tag(), fixture.tag);
    assert_eq!(target.commit(), fixture.commit);
    assert_eq!(target.version(), Version::stable(21));
    assert_eq!(target.version().to_string(), fixture.version);
    assert_eq!(fixture.tag, Version::stable(21).tag());
    assert_eq!(Accept::Json.value(), "application/vnd.github+json");
    assert_eq!(Accept::Binary.value(), "application/octet-stream");
    assert_eq!(target.team_id(), TEAM_ID);
    assert_eq!(target.manifest().id(), fixture.manifest_id);
    assert_eq!(target.manifest().name(), "release-manifest.json");
    assert_eq!(target.manifest().size(), fixture.manifest.len() as u64);
    assert_eq!(target.manifest().sha256(), hex(&fixture.manifest));
    assert_eq!(target.archive().id(), fixture.archive_id);
    assert_eq!(target.archive().name(), fixture.archive_name);
    assert_eq!(target.archive().size(), fixture.archive.len() as u64);
    assert_eq!(
        target.archive().sha256(),
        hex(&fixture.archive),
        "the archive pin must come from the manifest, not the asset list"
    );
    assert_eq!(target.signature().id(), fixture.signature_id);
    assert_eq!(
        target.signature().name(),
        format!("{}.sig", fixture.archive_name)
    );
    assert_eq!(target.signature().size(), fixture.signature.len() as u64);
    assert_eq!(target.signature().sha256(), hex(&fixture.signature));

    let calls = fake.calls();
    assert_eq!(
        calls
            .iter()
            .map(|call| call.url.as_str())
            .collect::<Vec<_>>(),
        vec![
            fixture.latest_url(),
            fixture.tag_url(),
            fixture.tag_ref_url(),
            fixture.manifest_url(),
        ]
    );
    assert!(calls
        .iter()
        .all(|call| call.authorization == Some("Bearer synthetic-read-only-token".to_owned())));
    assert!(calls
        .iter()
        .all(|call| call.user_agent == Some("Sluice-updater")));
    assert_eq!(calls[0].accept, Accept::Json);
    assert_eq!(calls[1].accept, Accept::Json);
    assert_eq!(calls[2].accept, Accept::Json);
    assert_eq!(calls[3].accept, Accept::Binary);
    assert!(calls[..3]
        .iter()
        .all(|call| call.timeout == Duration::from_secs(15)));
    assert_eq!(calls[3].timeout, Duration::from_secs(120));

    fake.clear_calls();
    let (pinned, mut archive, signature) = download(&github, &target).unwrap().into_parts();
    assert_eq!(pinned, target);
    let mut bytes = Vec::new();
    archive.read_to_end(&mut bytes).unwrap();
    assert_eq!(bytes, fixture.archive);
    assert_eq!(signature, fixture.signature);
    let calls = fake.calls();
    assert_eq!(
        calls
            .iter()
            .map(|call| call.url.as_str())
            .collect::<Vec<_>>(),
        vec![fixture.archive_url(), fixture.signature_url()]
    );
    assert!(calls.iter().all(|call| call.authorization.is_some()));
    assert!(calls
        .iter()
        .all(|call| call.user_agent == Some("Sluice-updater")));
    assert!(calls.iter().all(|call| call.accept == Accept::Binary));
    assert!(calls
        .iter()
        .all(|call| call.timeout == Duration::from_secs(120)));
}

#[test]
fn annotated_tags_are_dereferenced_to_the_commit() {
    let fixture = make_fixture(21);
    let fake = Fake::new();
    fixture.install(&fake);
    let tag_sha = "1".repeat(40);
    fake.add_json(
        fixture.tag_ref_url(),
        200,
        json!({
            "ref": format!("refs/tags/{}", fixture.tag),
            "object": { "type": "tag", "sha": tag_sha },
        })
        .to_string(),
    );
    fake.add_json(
        format!("{API}/git/tags/{tag_sha}"),
        200,
        json!({
            "sha": tag_sha,
            "tag": fixture.tag,
            "object": { "type": "commit", "sha": fixture.commit },
        })
        .to_string(),
    );

    let target = client(&fake, 0).discover().unwrap();
    assert_eq!(target.commit(), fixture.commit);
    assert!(fake
        .calls()
        .iter()
        .any(|call| call.url == format!("{API}/git/tags/{tag_sha}")));
}

#[test]
fn annotated_tag_objects_must_echo_the_requested_sha() {
    let fixture = make_fixture(21);
    let fake = Fake::new();
    fixture.install(&fake);
    let tag_sha = "1".repeat(40);
    fake.add_json(
        fixture.tag_ref_url(),
        200,
        json!({
            "ref": format!("refs/tags/{}", fixture.tag),
            "object": { "type": "tag", "sha": tag_sha },
        })
        .to_string(),
    );
    fake.add_json(
        format!("{API}/git/tags/{tag_sha}"),
        200,
        json!({
            "sha": "2".repeat(40),
            "object": { "type": "commit", "sha": fixture.commit },
        })
        .to_string(),
    );
    assert_error(client(&fake, 0).discover(), Code::SourceInvalid);
}

#[test]
fn nested_annotated_tags_are_bounded_and_must_end_at_a_commit() {
    let fixture = make_fixture(21);
    let fake = Fake::new();
    fixture.install(&fake);
    let first = "1".repeat(40);
    let second = "2".repeat(40);
    fake.add_json(
        fixture.tag_ref_url(),
        200,
        json!({
            "ref": format!("refs/tags/{}", fixture.tag),
            "object": { "type": "tag", "sha": first },
        })
        .to_string(),
    );
    fake.add_json(
        format!("{API}/git/tags/{first}"),
        200,
        json!({
            "sha": first,
            "tag": "intermediate-build-tag",
            "object": { "type": "tag", "sha": second },
        })
        .to_string(),
    );
    fake.add_json(
        format!("{API}/git/tags/{second}"),
        200,
        json!({
            "sha": second,
            "tag": fixture.tag,
            "object": { "type": "commit", "sha": fixture.commit },
        })
        .to_string(),
    );
    assert_eq!(
        client(&fake, 0).discover().unwrap().commit(),
        fixture.commit
    );

    let deep = make_fixture(21);
    let fake = Fake::new();
    deep.install(&fake);
    let shas: Vec<String> = (1..=6).map(|index| format!("{index:040x}")).collect();
    fake.add_json(
        deep.tag_ref_url(),
        200,
        json!({
            "ref": format!("refs/tags/{}", deep.tag),
            "object": { "type": "tag", "sha": shas[0] },
        })
        .to_string(),
    );
    for index in 0..5 {
        fake.add_json(
            format!("{API}/git/tags/{}", shas[index]),
            200,
            json!({
                "sha": shas[index],
                "tag": format!("nested-{index}"),
                "object": { "type": "tag", "sha": shas[index + 1] },
            })
            .to_string(),
        );
    }
    assert_error(client(&fake, 0).discover(), Code::SourceInvalid);
}

#[test]
fn draft_and_prerelease_releases_are_refused_without_further_requests() {
    for field in ["draft", "prerelease"] {
        let fixture = make_fixture(21);
        let fake = Fake::new();
        fixture.install(&fake);
        fake.add_json(
            fixture.latest_url(),
            200,
            fixture.release_body(|release| release[field] = true.into()),
        );
        assert_error(client(&fake, 0).discover(), Code::SourceInvalid);
        assert_eq!(fake.calls().len(), 1, "{field}");
    }
}

#[test]
fn the_release_must_be_strictly_newer_than_the_installed_version() {
    let fixture = make_fixture(21);
    for installed in [21, 22] {
        let fake = Fake::new();
        fixture.install(&fake);
        assert_error(client(&fake, installed).discover(), Code::SourceInvalid);
        assert_eq!(fake.calls().len(), 1, "installed {installed}");
    }

    let fake = Fake::new();
    fixture.install(&fake);
    assert!(client(&fake, 20).discover().is_ok());
}

#[test]
fn latest_and_tag_views_must_describe_the_same_release() {
    let fixture = make_fixture(21);
    let alternate = make_fixture(22);
    let fake = Fake::new();
    fixture.install(&fake);
    fake.add_json(fixture.tag_url(), 200, alternate.release.to_string());

    assert_error(client(&fake, 0).discover(), Code::SourceInvalid);
    assert_eq!(
        fake.calls()
            .iter()
            .map(|call| call.url.as_str())
            .collect::<Vec<_>>(),
        vec![fixture.latest_url(), fixture.tag_url()]
    );
}

#[test]
fn release_list_errors_are_rejected_before_any_asset_request() {
    let fixture = make_fixture(21);

    let cases: Vec<(&str, Mutation)> = vec![
        ("draft", Box::new(|release| release["draft"] = true.into())),
        (
            "prerelease",
            Box::new(|release| release["prerelease"] = true.into()),
        ),
        ("zero id", Box::new(|release| release["id"] = 0.into())),
        (
            "short tag",
            Box::new(|release| release["tag_name"] = "v0.1".into()),
        ),
        (
            "empty patch tag",
            Box::new(|release| release["tag_name"] = "v0.1.".into()),
        ),
        (
            "minor tag",
            Box::new(|release| release["tag_name"] = "v0.2.21".into()),
        ),
        (
            "leading zero",
            Box::new(|release| release["tag_name"] = "v0.1.021".into()),
        ),
        (
            "suffix tag",
            Box::new(|release| release["tag_name"] = "v0.1.21-rc1".into()),
        ),
        (
            "missing manifest",
            Box::new(|release| {
                release["assets"]
                    .as_array_mut()
                    .unwrap()
                    .retain(|asset| asset["name"] != "release-manifest.json");
            }),
        ),
        (
            "missing archive",
            Box::new(|release| {
                release["assets"]
                    .as_array_mut()
                    .unwrap()
                    .retain(|asset| !asset["name"].as_str().unwrap().ends_with(".tar.gz"));
            }),
        ),
        (
            "missing signature",
            Box::new(|release| {
                release["assets"]
                    .as_array_mut()
                    .unwrap()
                    .retain(|asset| !asset["name"].as_str().unwrap().ends_with(".sig"));
            }),
        ),
        (
            "duplicate name",
            Box::new(|release| {
                release["assets"].as_array_mut().unwrap().push(asset(
                    99_999,
                    "release-manifest.json",
                    1,
                ));
            }),
        ),
        (
            "duplicate id",
            Box::new(|release| {
                let id = release["assets"][0]["id"].clone();
                release["assets"][1]["id"] = id;
            }),
        ),
        (
            "not uploaded",
            Box::new(|release| release["assets"][0]["state"] = "starter".into()),
        ),
        (
            "zero size",
            Box::new(|release| release["assets"][0]["size"] = 0.into()),
        ),
        (
            "zero asset id",
            Box::new(|release| release["assets"][0]["id"] = 0.into()),
        ),
        (
            "path in name",
            Box::new(|release| release["assets"][0]["name"] = "../manifest".into()),
        ),
        (
            "too many assets",
            Box::new(|release| {
                release["assets"] = Value::Array(
                    (0..65)
                        .map(|index| asset(1_000 + index, &format!("extra-{index}"), 1))
                        .collect(),
                );
            }),
        ),
    ];

    for (name, mutate) in cases {
        let fake = Fake::new();
        fixture.install(&fake);
        let release = fixture.release_body(mutate);
        fake.add_json(fixture.latest_url(), 200, release.clone());
        fake.add_json(fixture.tag_url(), 200, release);
        let error = client(&fake, 0).discover().unwrap_err();
        assert_eq!(error.code(), Code::SourceInvalid, "{name}: {error}");
        assert!(
            !fake
                .calls()
                .iter()
                .any(|call| call.url.contains("/releases/assets/")),
            "{name} reached an asset request"
        );
    }
}

#[test]
fn tag_references_and_annotated_tags_must_match_the_selected_release() {
    let fixture = make_fixture(21);

    let cases: Vec<(&str, String)> = vec![
        (
            "wrong ref",
            json!({
                "ref": "refs/tags/v0.1.20",
                "object": { "type": "commit", "sha": fixture.commit },
            })
            .to_string(),
        ),
        (
            "uppercase sha",
            json!({
                "ref": format!("refs/tags/{}", fixture.tag),
                "object": { "type": "commit", "sha": fixture.commit.to_uppercase() },
            })
            .to_string(),
        ),
        (
            "short sha",
            json!({
                "ref": format!("refs/tags/{}", fixture.tag),
                "object": { "type": "commit", "sha": "abc" },
            })
            .to_string(),
        ),
        (
            "blob ref",
            json!({
                "ref": format!("refs/tags/{}", fixture.tag),
                "object": { "type": "blob", "sha": fixture.commit },
            })
            .to_string(),
        ),
    ];

    for (name, body) in cases {
        let fake = Fake::new();
        fixture.install(&fake);
        fake.add_json(fixture.tag_ref_url(), 200, body);
        let error = client(&fake, 0).discover().unwrap_err();
        assert_eq!(error.code(), Code::SourceInvalid, "{name}: {error}");
    }

    let fake = Fake::new();
    fixture.install(&fake);
    let tag_sha = "1".repeat(40);
    fake.add_json(
        fixture.tag_ref_url(),
        200,
        json!({
            "ref": format!("refs/tags/{}", fixture.tag),
            "object": { "type": "tag", "sha": tag_sha },
        })
        .to_string(),
    );
    fake.add_json(
        format!("{API}/git/tags/{tag_sha}"),
        200,
        json!({
            "sha": tag_sha,
            "tag": "build-pipeline-tag",
            "object": { "type": "commit", "sha": fixture.commit },
        })
        .to_string(),
    );
    // The ref names the release; the annotated tag's own name is not part of
    // the identity and may differ (for example, an intermediate build tag).
    assert_eq!(
        client(&fake, 0).discover().unwrap().commit(),
        fixture.commit
    );

    let fake = Fake::new();
    fixture.install(&fake);
    fake.add_json(
        fixture.tag_ref_url(),
        200,
        json!({
            "ref": format!("refs/tags/{}", fixture.tag),
            "object": { "type": "tag", "sha": tag_sha },
        })
        .to_string(),
    );
    fake.add_json(
        format!("{API}/git/tags/{tag_sha}"),
        200,
        json!({
            "sha": tag_sha,
            "tag": fixture.tag,
            "object": { "type": "blob", "sha": fixture.commit },
        })
        .to_string(),
    );
    assert_error(client(&fake, 0).discover(), Code::SourceInvalid);
}

#[test]
fn the_manifest_must_pin_the_exact_version_commit_team_and_updater_assets() {
    let fixture = make_fixture(21);
    let cases: Vec<(&str, Mutation)> = vec![
        (
            "schema",
            Box::new(|manifest| manifest["schema_version"] = 1.into()),
        ),
        (
            "version",
            Box::new(|manifest| manifest["version"] = "0.1.22".into()),
        ),
        (
            "minor version",
            Box::new(|manifest| manifest["version"] = "0.2.21".into()),
        ),
        (
            "leading zero version",
            Box::new(|manifest| manifest["version"] = "0.1.021".into()),
        ),
        (
            "commit",
            Box::new(|manifest| manifest["commit"] = "f".repeat(40).into()),
        ),
        (
            "team",
            Box::new(|manifest| manifest["team_id"] = "WRONGTEAM".into()),
        ),
        (
            "missing updater",
            Box::new(|manifest| manifest["updater"] = Value::Null),
        ),
        (
            "platform",
            Box::new(|manifest| manifest["updater"]["platform"] = "darwin-x86_64".into()),
        ),
        (
            "filename",
            Box::new(|manifest| manifest["updater"]["filename"] = "other.tar.gz".into()),
        ),
        (
            "signature filename",
            Box::new(|manifest| manifest["updater"]["signature_filename"] = "other.sig".into()),
        ),
        (
            "size",
            Box::new(|manifest| manifest["updater"]["size"] = 1.into()),
        ),
        (
            "archive hash",
            Box::new(|manifest| manifest["updater"]["sha256"] = "A".repeat(64).into()),
        ),
        (
            "short signature hash",
            Box::new(|manifest| manifest["updater"]["signature_sha256"] = "abc".into()),
        ),
        (
            "extra updater field",
            Box::new(|manifest| manifest["updater"]["extra"] = true.into()),
        ),
    ];

    for (name, mutate) in cases {
        let error = manifest_error(&fixture, mutate);
        assert_eq!(
            error.code(),
            Code::ReleaseManifestInvalid,
            "{name}: {error}"
        );
    }
}

#[test]
fn updater_asset_sizes_are_bounded_before_download() {
    let fixture = make_fixture(21);

    let mut release = fixture.release.clone();
    release["assets"]
        .as_array_mut()
        .unwrap()
        .iter_mut()
        .find(|asset| asset["name"].as_str().unwrap().ends_with(".sig"))
        .unwrap()["size"] = (signature::MAX_SIGNATURE_BYTES + 1).into();
    let fake = Fake::new();
    fixture.install(&fake);
    fake.add_json(fixture.latest_url(), 200, release.to_string());
    fake.add_json(fixture.tag_url(), 200, release.to_string());
    assert_eq!(
        client(&fake, 0).discover().unwrap_err().code(),
        Code::ReleaseManifestInvalid
    );
    assert!(!fake
        .calls()
        .iter()
        .any(|call| call.url == fixture.signature_url()));

    let mut release = fixture.release.clone();
    release["assets"]
        .as_array_mut()
        .unwrap()
        .iter_mut()
        .find(|asset| asset["name"].as_str().unwrap().ends_with(".tar.gz"))
        .unwrap()["size"] = (1024_u64 * 1024 * 1024 + 1).into();
    let fake = Fake::new();
    fixture.install(&fake);
    fake.add_json(fixture.latest_url(), 200, release.to_string());
    fake.add_json(fixture.tag_url(), 200, release.to_string());
    assert_eq!(
        client(&fake, 0).discover().unwrap_err().code(),
        Code::ReleaseManifestInvalid
    );
}

#[test]
fn signature_response_stops_one_byte_past_the_verifier_bound() {
    let mut fixture = make_fixture(21);
    let mut envelope = b"untrusted comment: ".to_vec();
    envelope.resize(3072, b'A');
    let signature = STANDARD.encode(envelope).into_bytes();
    assert_eq!(signature.len(), 4096);
    fixture.set_signature(signature);
    let (fake, target) = discovered(&fixture);
    assert!(download(&client(&fake, 0), &target).is_ok());

    let delivered = Arc::new(AtomicUsize::new(0));
    let counter = Arc::clone(&delivered);
    fake.add_stream(fixture.signature_url(), BINARY_CONTENT_TYPE, move || {
        ResponseBody::from_reader(CountingReader {
            remaining: 8192,
            delivered: Arc::clone(&counter),
        })
    });
    assert_error(download(&client(&fake, 0), &target), Code::TooLarge);
    assert_eq!(delivered.load(Ordering::SeqCst), 4097);
}

#[test]
fn download_verifies_size_and_digest_for_both_pinned_assets() {
    let fixture = make_fixture(21);

    let (fake, target) = discovered(&fixture);
    let mut wrong = fixture.archive.clone();
    wrong[0] ^= 0xff;
    fake.add(fixture.archive_url(), 200, wrong);
    assert_error(download(&client(&fake, 0), &target), Code::BundleMismatch);

    let (fake, target) = discovered(&fixture);
    fake.add(fixture.archive_url(), 200, b"short".to_vec());
    assert_error(download(&client(&fake, 0), &target), Code::BundleMismatch);

    let (fake, target) = discovered(&fixture);
    fake.add(
        fixture.archive_url(),
        200,
        b"{\"message\":\"Not Found\"}".to_vec(),
    );
    assert_error(download(&client(&fake, 0), &target), Code::BundleMismatch);

    let (fake, target) = discovered(&fixture);
    let mut wrong = fixture.signature.clone();
    wrong[0] ^= 0xff;
    fake.add(fixture.signature_url(), 200, wrong);
    assert_error(download(&client(&fake, 0), &target), Code::SignatureInvalid);

    let (fake, target) = discovered(&fixture);
    fake.add(fixture.signature_url(), 200, b"short".to_vec());
    assert_error(download(&client(&fake, 0), &target), Code::SignatureInvalid);
}

#[test]
fn archive_download_stops_at_the_pinned_size_plus_one() {
    let fixture = make_fixture(21);
    let (fake, target) = discovered(&fixture);
    let delivered = Arc::new(AtomicUsize::new(0));
    let counter = Arc::clone(&delivered);
    let pinned = fixture.archive.len() as u64;
    fake.add_stream(fixture.archive_url(), BINARY_CONTENT_TYPE, move || {
        ResponseBody::from_reader(CountingReader {
            remaining: 16 * 1024 * 1024,
            delivered: Arc::clone(&counter),
        })
    });

    assert_error(download(&client(&fake, 0), &target), Code::BundleMismatch);
    assert_eq!(
        delivered.load(Ordering::SeqCst) as u64,
        pinned + 1,
        "the transport must not pull an over-long archive into memory"
    );
}

#[test]
fn downloaded_archive_is_an_unlinked_read_only_descriptor() {
    let fixture = make_fixture(21);
    let (fake, target) = discovered(&fixture);
    let staging = private_staging();
    let path = staging.path().to_owned();
    let body = fixture.archive.clone();
    fake.add_stream(fixture.archive_url(), BINARY_CONTENT_TYPE, move || {
        assert!(fs::read_dir(&path).unwrap().next().is_none());
        ResponseBody::from_bytes(body.clone())
    });
    let (_, mut archive, _) = client(&fake, 0)
        .download(&target, &File::open(staging.path()).unwrap())
        .unwrap()
        .into_parts();
    staging.close().unwrap();
    let metadata = archive.metadata().unwrap();
    assert_eq!(metadata.uid(), unsafe { libc::geteuid() });
    assert_eq!(metadata.permissions().mode() & 0o777, 0o600);
    assert_eq!(metadata.nlink(), 0, "archive must have no reopenable name");
    assert!(archive.write_all(b"must not be writable").is_err());
    let mut bytes = Vec::new();
    archive.read_to_end(&mut bytes).unwrap();
    assert_eq!(bytes, fixture.archive);
}

#[test]
fn nonprivate_staging_is_rejected_before_the_archive_request() {
    let fixture = make_fixture(21);
    let (fake, target) = discovered(&fixture);
    let staging = private_staging();
    let directory = File::open(staging.path()).unwrap();
    fake.clear_calls();

    directory
        .set_permissions(fs::Permissions::from_mode(0o750))
        .unwrap();
    assert_error(client(&fake, 0).download(&target, &directory), Code::Io);

    directory
        .set_permissions(fs::Permissions::from_mode(0o700))
        .unwrap();
    let chmod = Command::new("/bin/chmod")
        .args(["+a", "everyone allow list,search,add_file"])
        .arg(staging.path())
        .output()
        .unwrap();
    assert!(
        chmod.status.success(),
        "{}",
        String::from_utf8_lossy(&chmod.stderr)
    );
    assert_eq!(directory.metadata().unwrap().mode() & 0o777, 0o700);
    assert_error(client(&fake, 0).download(&target, &directory), Code::Io);
    assert!(fake.calls().is_empty());
    assert!(fs::read_dir(staging.path()).unwrap().next().is_none());
}

#[test]
fn metadata_download_stops_one_byte_past_its_bound() {
    let fixture = make_fixture(21);
    let fake = Fake::new();
    fixture.install(&fake);
    let delivered = Arc::new(AtomicUsize::new(0));
    let counter = Arc::clone(&delivered);
    fake.add_stream(fixture.latest_url(), JSON_CONTENT_TYPE, move || {
        ResponseBody::from_reader(CountingReader {
            remaining: 8 * 1024 * 1024,
            delivered: Arc::clone(&counter),
        })
    });
    fake.add_json(fixture.tag_url(), 200, fixture.release.to_string());
    fake.add_json(fixture.tag_ref_url(), 200, b"{}".to_vec());

    assert_error(client(&fake, 0).discover(), Code::TooLarge);
    assert_eq!(delivered.load(Ordering::SeqCst), 1024 * 1024 + 1);
}

#[test]
fn binary_assets_reject_json_content_types_even_with_matching_bytes() {
    let fixture = make_fixture(21);
    let (fake, target) = discovered(&fixture);

    fake.add_typed(
        fixture.archive_url(),
        200,
        Some("application/json; charset=utf-8"),
        fixture.archive.clone(),
    );
    assert_error(download(&client(&fake, 0), &target), Code::Protocol);

    let (fake, target) = discovered(&fixture);
    fake.add_typed(
        fixture.signature_url(),
        200,
        Some("application/vnd.github+json"),
        fixture.signature.clone(),
    );
    assert_error(download(&client(&fake, 0), &target), Code::Protocol);
}

#[test]
fn downloaded_assets_must_keep_their_pinned_framing() {
    let mut fixture = make_fixture(21);
    fixture.set_archive(b"not a gzip stream".to_vec());
    let (fake, target) = discovered(&fixture);
    assert_error(download(&client(&fake, 0), &target), Code::BundleMismatch);

    let mut fixture = make_fixture(21);
    fixture.set_signature(b"not a minisign envelope".to_vec());
    let (fake, target) = discovered(&fixture);
    assert_error(download(&client(&fake, 0), &target), Code::SignatureInvalid);

    let mut fixture = make_fixture(21);
    fixture.set_signature(
        STANDARD
            .encode(b"base64 but not a minisign box")
            .into_bytes(),
    );
    let (fake, target) = discovered(&fixture);
    assert_error(download(&client(&fake, 0), &target), Code::SignatureInvalid);
}

#[test]
fn the_manifest_response_is_size_checked_and_bounded() {
    let fixture = make_fixture(21);

    let fake = Fake::new();
    fixture.install(&fake);
    fake.add(
        fixture.manifest_url(),
        200,
        b"not the pinned length".to_vec(),
    );
    assert_eq!(
        client(&fake, 0).discover().unwrap_err().code(),
        Code::ReleaseManifestInvalid
    );

    let fake = Fake::new();
    fixture.install(&fake);
    fake.add(fixture.manifest_url(), 200, vec![b' '; 64 * 1024 + 1]);
    assert_eq!(
        client(&fake, 0).discover().unwrap_err().code(),
        Code::TooLarge
    );
}

#[test]
fn metadata_responses_are_bounded_before_json_parsing() {
    let fixture = make_fixture(21);
    let fake = Fake::new();
    fixture.install(&fake);
    let mut release = fixture.release.clone();
    release["padding"] = "x".repeat(1024 * 1024).into();
    fake.add_json(fixture.latest_url(), 200, release.to_string());

    assert_eq!(
        client(&fake, 0).discover().unwrap_err().code(),
        Code::TooLarge
    );
    assert_eq!(fake.calls().len(), 1);
}

#[test]
fn duplicate_json_keys_are_rejected_at_every_boundary() {
    let fixture = make_fixture(21);

    let fake = Fake::new();
    fixture.install(&fake);
    fake.add_json(
        fixture.latest_url(),
        200,
        format!(
            r#"{{"id":1,"id":2,"tag_name":"{}","draft":false,"prerelease":false,"assets":[]}}"#,
            fixture.tag
        ),
    );
    assert_error(client(&fake, 0).discover(), Code::Protocol);

    let fake = Fake::new();
    fixture.install(&fake);
    let tagged =
        fixture
            .release
            .to_string()
            .replacen("\"draft\":", "\"draft\":false,\"draft\":", 1);
    fake.add_json(fixture.tag_url(), 200, tagged);
    assert_error(client(&fake, 0).discover(), Code::Protocol);

    let fake = Fake::new();
    fixture.install(&fake);
    let manifest = String::from_utf8(fixture.manifest.clone())
        .unwrap()
        .replacen("\"version\":", "\"version\":\"0.1.21\",\"version\":", 1);
    fake.add(fixture.manifest_url(), 200, manifest);
    assert_error(client(&fake, 0).discover(), Code::ReleaseManifestInvalid);
}

#[test]
fn api_statuses_are_mapped_without_treating_not_found_as_up_to_date() {
    for (status, code) in [
        (301, Code::RedirectRefused),
        (302, Code::RedirectRefused),
        (401, Code::TokenInvalid),
        (403, Code::TokenInvalid),
        (404, Code::TokenInvalid),
        (408, Code::Timeout),
        (418, Code::Protocol),
        (429, Code::ConnectFailed),
        (500, Code::ConnectFailed),
        (503, Code::ConnectFailed),
    ] {
        let fake = Fake::new();
        fake.status(format!("{API}/releases/latest"), status);
        let error = client(&fake, 0).discover().unwrap_err();
        assert_eq!(error.code(), code, "latest status {status}: {error}");
    }

    let fixture = make_fixture(21);
    for (status, code) in [
        (401, Code::TokenInvalid),
        (404, Code::SourceInvalid),
        (408, Code::Timeout),
        (418, Code::Protocol),
        (429, Code::ConnectFailed),
    ] {
        let fake = Fake::new();
        fixture.install(&fake);
        fake.status(fixture.tag_url(), status);
        let error = client(&fake, 0).discover().unwrap_err();
        assert_eq!(error.code(), code, "tag status {status}: {error}");
    }

    let fake = Fake::new();
    fixture.install(&fake);
    fake.status(fixture.tag_ref_url(), 404);
    assert_eq!(
        client(&fake, 0).discover().unwrap_err().code(),
        Code::SourceInvalid
    );

    let fake = Fake::new();
    fixture.install(&fake);
    fake.status(fixture.manifest_url(), 404);
    assert_eq!(
        client(&fake, 0).discover().unwrap_err().code(),
        Code::SourceChanged
    );
}

#[test]
fn asset_statuses_are_mapped_without_accepting_errors_as_bytes() {
    let fixture = make_fixture(21);
    for (status, code) in [
        (301, Code::RedirectRefused),
        (302, Code::RedirectRefused),
        (401, Code::TokenInvalid),
        (403, Code::TokenInvalid),
        (404, Code::SourceChanged),
        (408, Code::Timeout),
        (418, Code::Protocol),
        (429, Code::ConnectFailed),
        (500, Code::ConnectFailed),
        (503, Code::ConnectFailed),
    ] {
        let (fake, target) = discovered(&fixture);
        fake.status(fixture.archive_url(), status);
        let error = error_of(download(&client(&fake, 0), &target));
        assert_eq!(error.code(), code, "asset status {status}: {error}");
    }

    let (fake, target) = discovered(&fixture);
    fake.status(fixture.signature_url(), 404);
    assert_error(download(&client(&fake, 0), &target), Code::SourceChanged);
}

#[test]
fn a_single_302_may_only_target_the_exact_unauthenticated_https_release_host() {
    let fixture = make_fixture(21);
    let (fake, target) = discovered(&fixture);
    fake.redirect(fixture.archive_url(), CDN.replacen(".com/", ".com:443/", 1));
    fake.add(CDN, 200, fixture.archive.clone());

    let (_, mut archive, _) = download(&client(&fake, 0), &target).unwrap().into_parts();
    let mut bytes = Vec::new();
    archive.read_to_end(&mut bytes).unwrap();
    assert_eq!(bytes, fixture.archive);
    let calls = fake.calls();
    assert_eq!(
        calls
            .iter()
            .map(|call| call.url.as_str())
            .collect::<Vec<_>>(),
        vec![
            fixture.latest_url(),
            fixture.tag_url(),
            fixture.tag_ref_url(),
            fixture.manifest_url(),
            fixture.archive_url(),
            CDN.to_owned(),
            fixture.signature_url(),
        ]
    );
    let redirected = calls
        .iter()
        .find(|call| call.url == CDN)
        .expect("the allowlisted redirect was not followed");
    assert_eq!(
        redirected.authorization, None,
        "the release-assets host must never receive the API credential"
    );
    assert_eq!(redirected.accept, Accept::Binary);
    assert_eq!(redirected.timeout, Duration::from_secs(120));
}

#[test]
fn redirects_to_any_other_target_are_refused_before_a_second_request() {
    let fixture = make_fixture(21);
    for location in [
        "http://release-assets.githubusercontent.com/github-production/1",
        "https://release-assets.githubusercontent.com.evil.invalid/1",
        "https://evil.invalid/release-assets.githubusercontent.com/1",
        "https://user@release-assets.githubusercontent.com/1",
        "https://user:password@release-assets.githubusercontent.com/1",
        "https://@release-assets.githubusercontent.com/1",
        "https:///@release-assets.githubusercontent.com/1",
        "https:///release-assets.githubusercontent.com/1",
        "https://release-assets.githubusercontent.com:0443/1",
        "https://release-assets.githubusercontent.com:/1",
        "https://%72elease-assets.githubusercontent.com/1",
        "HTTPS://release-assets.githubusercontent.com/1",
        "https://RELEASE-ASSETS.githubusercontent.com/1",
        " https://release-assets.githubusercontent.com/1",
        "https://release-assets.githubusercontent.com\\1",
        "https://:pass@release-assets.githubusercontent.com/1",
        "https://release-assets.githubusercontent.com:444/1",
        "https://release-assets.githubusercontent.com/1#fragment",
        "https://release-assets.githubusercontent.com./1",
        "/relative/1",
        "",
    ] {
        let (fake, target) = discovered(&fixture);
        fake.redirect(fixture.archive_url(), location);
        let error = error_of(download(&client(&fake, 0), &target));
        assert_eq!(
            error.code(),
            Code::RedirectRefused,
            "accepted {location:?}: {error}"
        );
        assert_eq!(
            fake.calls().len(),
            5,
            "{location:?} triggered a follow-up request"
        );
        assert!(
            !fake.calls().iter().any(|call| call
                .url
                .starts_with("https://release-assets.githubusercontent.com")),
            "{location:?} reached the release-assets host"
        );
    }
}

#[test]
fn redirect_follow_up_must_not_chain_and_is_unauthenticated() {
    let fixture = make_fixture(21);

    let (fake, target) = discovered(&fixture);
    fake.redirect(fixture.archive_url(), CDN);
    fake.redirect(CDN, "https://release-assets.githubusercontent.com/second");
    assert_error(download(&client(&fake, 0), &target), Code::RedirectRefused);
    assert_eq!(fake.calls().len(), 6);
    assert_eq!(
        fake.calls()[5].authorization,
        None,
        "the follow-up request must remain unauthenticated"
    );
    assert_eq!(
        fake.calls()[5].user_agent,
        None,
        "the release-assets follow-up is not an API request"
    );
    assert!(fake.calls()[..5]
        .iter()
        .all(|call| call.user_agent == Some("Sluice-updater")));

    for (status, code) in [
        (401, Code::Protocol),
        (403, Code::Protocol),
        (404, Code::SourceChanged),
        (408, Code::Timeout),
        (429, Code::ConnectFailed),
        (500, Code::ConnectFailed),
        (503, Code::ConnectFailed),
    ] {
        let (fake, target) = discovered(&fixture);
        fake.redirect(fixture.archive_url(), CDN);
        fake.status(CDN, status);
        let error = error_of(download(&client(&fake, 0), &target));
        assert_eq!(error.code(), code, "follow-up status {status}: {error}");
    }
}

#[test]
fn asset_requests_use_the_numeric_asset_id_and_binary_media_type() {
    let fixture = make_fixture(21);
    let (fake, target) = discovered(&fixture);
    fake.clear_calls();
    download(&client(&fake, 0), &target).unwrap();

    let calls = fake.calls();
    assert_eq!(calls.len(), 2);
    assert!(calls[0]
        .url
        .ends_with(&format!("/releases/assets/{}", fixture.archive_id)));
    assert!(calls[1]
        .url
        .ends_with(&format!("/releases/assets/{}", fixture.signature_id)));
    assert!(calls
        .iter()
        .all(|call| !call.url.contains(&fixture.archive_name)));
    assert!(calls.iter().all(|call| call.accept == Accept::Binary));
    assert!(calls
        .iter()
        .all(|call| call.user_agent == Some("Sluice-updater")));
}

#[test]
fn revalidation_accepts_an_unchanged_tuple_and_rejects_a_changed_stable_pointer() {
    let fixture = make_fixture(21);
    let fake = Fake::new();
    fixture.install(&fake);
    let github = client(&fake, 0);
    let target = github.discover().unwrap();

    fake.clear_calls();
    github.revalidate(&target).unwrap();
    assert_eq!(
        fake.calls()
            .iter()
            .map(|call| call.url.as_str())
            .collect::<Vec<_>>(),
        vec![
            fixture.latest_url(),
            fixture.tag_url(),
            fixture.tag_ref_url(),
            fixture.manifest_url(),
            fixture.latest_url(),
        ]
    );

    let alternate = make_fixture(22);
    alternate.install(&fake);
    let error = github.revalidate(&target).unwrap_err();
    assert_eq!(error.code(), Code::SourceChanged);
}

#[test]
fn revalidation_rejects_a_pointer_that_changes_after_the_tuple_is_read() {
    let fixture = make_fixture(21);
    let alternate = make_fixture(22);
    let fake = Fake::new();
    fixture.install(&fake);
    let github = client(&fake, 0);
    let target = github.discover().unwrap();

    fake.clear_calls();
    fake.sequence(
        fixture.latest_url(),
        vec![fixture.release.to_string(), alternate.release.to_string()],
    );
    let error = github.revalidate(&target).unwrap_err();
    assert_eq!(error.code(), Code::SourceChanged);
    assert_eq!(fake.calls().len(), 5);
    assert_eq!(
        fake.calls().last().unwrap().url,
        fixture.latest_url(),
        "the stable pointer must be re-read as the final request"
    );
}

#[test]
fn revalidation_rejects_a_newer_pointer_instead_of_silently_selecting_it() {
    let fixture = make_fixture(21);
    let fake = Fake::new();
    fixture.install(&fake);
    let github = client(&fake, 0);
    let target = github.discover().unwrap();

    let older = make_fixture(20);
    older.install(&fake);
    assert_error(github.revalidate(&target), Code::SourceChanged);

    let alternate = make_fixture(22);
    alternate.install(&fake);
    assert_error(github.revalidate(&target), Code::SourceChanged);
    assert_eq!(
        github.discover().unwrap().version(),
        Version::stable(22),
        "a fresh explicit discovery may select the new stable release"
    );
}

#[test]
fn revalidation_detects_release_asset_and_manifest_changes() {
    let fixture = make_fixture(21);

    let (fake, target) = discovered(&fixture);
    let mut release = fixture.release.clone();
    release["id"] = (fixture.release_id + 1).into();
    fake.add_json(fixture.latest_url(), 200, release.to_string());
    fake.add_json(fixture.tag_url(), 200, release.to_string());
    assert_error(client(&fake, 0).revalidate(&target), Code::SourceChanged);

    let (fake, target) = discovered(&fixture);
    let mut release = fixture.release.clone();
    release["assets"][1]["id"] = (fixture.archive_id + 1).into();
    fake.add_json(fixture.latest_url(), 200, release.to_string());
    fake.add_json(fixture.tag_url(), 200, release.to_string());
    assert_error(client(&fake, 0).revalidate(&target), Code::SourceChanged);

    let (fake, target) = discovered(&fixture);
    let manifest = String::from_utf8(fixture.manifest.clone())
        .unwrap()
        .replace("\"cloud_run_id\":\"123\"", "\"cloud_run_id\":\"124\"");
    fake.add(fixture.manifest_url(), 200, manifest);
    assert_error(client(&fake, 0).revalidate(&target), Code::SourceChanged);
}

#[test]
fn a_target_is_not_reusable_after_the_installed_version_catches_up() {
    let fixture = make_fixture(21);
    let (fake, target) = discovered(&fixture);
    fake.clear_calls();

    assert_error(download(&client(&fake, 21), &target), Code::SourceInvalid);
    assert_error(client(&fake, 21).revalidate(&target), Code::SourceInvalid);
    assert!(fake.calls().is_empty());
}

#[test]
fn reqwest_adapter_streams_chunked_bodies_and_surfaces_headers() {
    let listener = TcpListener::bind("127.0.0.1:0").unwrap();
    let address = listener.local_addr().unwrap();
    let server = thread::spawn(move || {
        let mut stream = listener.accept().unwrap().0;
        let request = read_request_head(&mut stream);
        assert!(
            request.starts_with("GET /chunked HTTP/1.1\r\n"),
            "{request}"
        );
        assert!(
            request
                .to_ascii_lowercase()
                .contains("accept: application/octet-stream"),
            "{request}"
        );
        assert!(
            !request.to_ascii_lowercase().contains("authorization:"),
            "unauthenticated request must not carry credentials: {request}"
        );
        assert!(
            header_values(&request, "user-agent").is_empty(),
            "a non-API request must not add a User-Agent: {request}"
        );
        stream
            .write_all(
                b"HTTP/1.1 200 OK\r\n\
                  Content-Type: application/octet-stream\r\n\
                  Transfer-Encoding: chunked\r\n\
                  Connection: close\r\n\
                  \r\n\
                  3\r\nabc\r\n\
                  2\r\nde\r\n\
                  0\r\n\r\n",
            )
            .unwrap();
        stream.flush().unwrap();
    });

    let transport = ReqwestTransport::new().unwrap();
    let request = TransportRequest::new(
        format!("http://{address}/chunked"),
        None,
        Accept::Binary,
        Duration::from_secs(5),
    );
    let response = transport.get(&request).unwrap();
    assert_eq!(response.status, 200);
    assert_eq!(
        response.content_type.as_deref(),
        Some("application/octet-stream")
    );
    let mut body = String::new();
    response.body.take(8).read_to_string(&mut body).unwrap();
    assert_eq!(body, "abcde");
    server.join().unwrap();
}

#[test]
fn reqwest_adapter_sends_the_fixed_updater_user_agent_to_an_api_request() {
    let listener = TcpListener::bind("127.0.0.1:0").unwrap();
    let address = listener.local_addr().unwrap();
    let server = thread::spawn(move || {
        let mut stream = listener.accept().unwrap().0;
        let request = read_request_head(&mut stream);
        stream
            .write_all(
                b"HTTP/1.1 200 OK\r\n\
                  Content-Type: application/json\r\n\
                  Content-Length: 2\r\n\
                  Connection: close\r\n\
                  \r\n\
                  {}",
            )
            .unwrap();
        stream.flush().unwrap();
        request
    });

    let transport = ReqwestTransport::new().unwrap();
    let request = TransportRequest::new(
        format!("http://{address}/releases/latest"),
        None,
        Accept::Json,
        Duration::from_secs(5),
    )
    .for_github_api();
    let response = transport.get(&request).unwrap();
    assert_eq!(response.status, 200);
    response
        .body
        .take(4)
        .read_to_string(&mut String::new())
        .unwrap();

    let raw = server.join().unwrap();
    // An exact match is also the assertion that the value carries no OS,
    // device, version or token text.
    assert_eq!(
        header_values(&raw, "user-agent"),
        ["Sluice-updater"],
        "{raw}"
    );
}

struct CountingReader {
    remaining: usize,
    delivered: Arc<AtomicUsize>,
}

impl Read for CountingReader {
    fn read(&mut self, buffer: &mut [u8]) -> io::Result<usize> {
        if self.remaining == 0 {
            return Ok(0);
        }
        let take = self.remaining.min(buffer.len());
        buffer[..take].fill(b'A');
        self.remaining -= take;
        self.delivered.fetch_add(take, Ordering::SeqCst);
        Ok(take)
    }
}

fn read_request_head(stream: &mut TcpStream) -> String {
    let mut head = Vec::new();
    let mut byte = [0u8; 1];
    while !head.ends_with(b"\r\n\r\n") {
        if stream.read(&mut byte).unwrap() != 1 {
            break;
        }
        head.push(byte[0]);
    }
    String::from_utf8(head).unwrap()
}

fn header_values(head: &str, name: &str) -> Vec<String> {
    head.lines()
        .skip(1)
        .filter_map(|line| line.split_once(':'))
        .filter(|(key, _)| key.eq_ignore_ascii_case(name))
        .map(|(_, value)| value.trim().to_owned())
        .collect()
}

#[test]
fn reqwest_adapter_does_not_follow_redirects() {
    let listener = TcpListener::bind("127.0.0.1:0").unwrap();
    let address = listener.local_addr().unwrap();
    let location = format!("http://{address}/not-followed");
    let response = format!(
        "HTTP/1.1 302 Found\r\nLocation: {location}\r\nContent-Length: 0\r\nConnection: close\r\n\r\n"
    );
    let server = thread::spawn(move || {
        let mut stream = listener.accept().unwrap().0;
        read_request_head(&mut stream);
        stream.write_all(response.as_bytes()).unwrap();
        stream.flush().unwrap();
    });

    let transport = ReqwestTransport::new().unwrap();
    let request = TransportRequest::new(
        format!("http://{address}/redirect"),
        None,
        Accept::Binary,
        Duration::from_secs(5),
    );
    let response = transport.get(&request).unwrap();
    assert_eq!(response.status, 302);
    assert_eq!(response.location.as_deref(), Some(location.as_str()));
    server.join().unwrap();
}

#[test]
fn the_positive_fixture_is_the_real_five_asset_v2_release() {
    let fixture = make_fixture(21);
    let names = fixture.release["assets"]
        .as_array()
        .unwrap()
        .iter()
        .map(|asset| asset["name"].as_str().unwrap().to_owned())
        .collect::<Vec<_>>();
    assert_eq!(
        names,
        vec![
            "release-manifest.json".to_owned(),
            fixture.archive_name.clone(),
            format!("{}.sig", fixture.archive_name),
            fixture.dmg_name.clone(),
            format!("{}.sha256", fixture.dmg_name),
        ]
    );
    assert_eq!(names.len(), 5);
    assert_eq!(
        fixture.archive[..2],
        [0x1f, 0x8b],
        "the archive fixture must be gzip framed"
    );
    let decoded = STANDARD.decode(&fixture.signature).unwrap();
    assert!(decoded.starts_with(b"untrusted comment: signature from tauri secret key\n"));
}

#[test]
fn tokens_are_validated_without_exposing_their_value() {
    assert_eq!(error_of(Token::new("")).code(), Code::TokenMissing);
    assert_eq!(
        error_of(Token::new("line\nbreak")).code(),
        Code::TokenInvalid
    );
    assert_eq!(
        error_of(Token::new("x".repeat(513))).code(),
        Code::TokenInvalid
    );
    assert!(Token::new("synthetic-token_123").is_ok());

    let error = error_of(Token::new("line\nbreak"));
    assert_eq!(
        format!("{error}"),
        "TokenInvalid: authorization token contains invalid bytes"
    );
    assert!(!format!("{error}").contains("line"));
}

#[test]
fn transport_failures_map_to_fixed_non_sensitive_errors() {
    for (failure, code) in [
        (TransportError::Timeout, Code::Timeout),
        (TransportError::Connect, Code::ConnectFailed),
        (TransportError::Io, Code::Io),
    ] {
        let github = GitHub::new(Failing(failure), token(), Version::stable(0));
        let error = error_of(github.discover());
        assert_eq!(error.code(), code, "{failure:?}");
        assert!(!error.detail().contains("synthetic"));
    }
}

#[test]
fn strict_tag_and_manifest_versions_are_not_loosened_by_download() {
    let fixture = make_fixture(21);
    let fake = Fake::new();
    fixture.install(&fake);
    fake.add_json(
        fixture.latest_url(),
        200,
        fixture.release_body(|release| release["tag_name"] = "v0.1.999999999999999999999".into()),
    );
    assert_error(client(&fake, 0).discover(), Code::SourceInvalid);

    let fake = Fake::new();
    fixture.install(&fake);
    fake.add_json(
        fixture.latest_url(),
        200,
        fixture.release_body(|release| release["tag_name"] = "v0.1.18446744073709551616".into()),
    );
    assert_error(client(&fake, 0).discover(), Code::SourceInvalid);
}
