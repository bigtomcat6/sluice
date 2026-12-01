//! Read-only stable-release discovery and pinned asset download for the future
//! client updater.
//!
//! This module is deliberately not declared in `main.rs`: it exposes no Tauri
//! command, IPC, launcher or WebView entry and is compiled only by offline
//! fixture targets. A later slice wires it to
//! the Keychain-backed token, the intent record and the install/swap path.
//!
//! Scope: the fixed private repository API, the formal `v0.1.x` tag, one
//! immutable release tuple and its v2 updater manifest. Assets are addressed
//! only by numeric GitHub asset ID. The API request may answer `200`, or a
//! single `302` to the exact HTTPS release-assets host; the follow-up GET is
//! unauthenticated and never follows another redirect. No URL, token or
//! signature is logged.
//!
//! Transport is injected so every rule here is exercised offline. The
//! `TransportResponse` body is a pull reader, not a buffer: metadata is read to
//! at most its bound plus one byte, and the archive is streamed into an
//! unlinked private file while its bound and pinned size are enforced. The
//! archive is still untrusted; the read-only descriptor is handed directly to
//! the signature verifier without a path reopen or whole-archive buffer.

#![cfg(target_os = "macos")]

use super::signature;
use crate::{
    error::Code,
    manager::hash::{sha256_bytes, sha256_reader},
};
use base64::{engine::general_purpose::STANDARD, Engine};
use reqwest::Url;
use serde::{de::DeserializeOwned, Deserialize};
use std::{
    collections::HashSet,
    fmt,
    fs::{File, Metadata},
    io::{self, Read, Seek, Write},
    mem::MaybeUninit,
    os::{
        fd::{AsRawFd, FromRawFd},
        unix::fs::{FileExt, MetadataExt},
    },
    time::Duration,
};

const API_ROOT: &str = "https://api.github.com/repos/bigtomcat6/sluice";
/// GitHub REST rejects API requests that omit a User-Agent. This fixed value
/// names only the updater; it carries no OS, device, version or credential.
const API_USER_AGENT: &str = "Sluice-updater";
const STABLE_TAG_PREFIX: &str = "v0.1.";
const STABLE_VERSION_PREFIX: &str = "0.1.";
const TEAM_ID: &str = "XD63JV858G";
const MANIFEST_NAME: &str = "release-manifest.json";
const PLATFORM: &str = "darwin-aarch64";
const REDIRECT_HOST: &str = "release-assets.githubusercontent.com";
const REDIRECT_AUTHORITY_WITH_PORT: &str = "release-assets.githubusercontent.com:443";

const MAX_TOKEN_BYTES: usize = 512;
const MAX_RELEASE_JSON: usize = 1024 * 1024;
const MAX_GIT_JSON: usize = 64 * 1024;
const MAX_MANIFEST_BYTES: u64 = 64 * 1024;
const MAX_SIGNATURE_BYTES: u64 = signature::MAX_SIGNATURE_BYTES as u64;
const MAX_ARCHIVE_BYTES: u64 = 1024 * 1024 * 1024;
const MAX_ASSETS: usize = 64;
const MAX_ASSET_NAME_BYTES: usize = 255;
const MAX_TAG_DEPTH: usize = 5;
const MAX_LOCATION_BYTES: usize = 4096;
const MAX_JSON_DEPTH: usize = 32;

const METADATA_TIMEOUT: Duration = Duration::from_secs(15);
const ASSET_TIMEOUT: Duration = Duration::from_secs(120);

/// The `.sig` asset is base64 of a text minisign box, whose first line is an
/// untrusted comment. This is only download framing; `update::signature` owns
/// the exact line and key validation.
const SIGNATURE_BOX_PREFIX: &[u8] = b"untrusted comment: ";
const GZIP_MAGIC: [u8; 2] = [0x1f, 0x8b];

/// A local error with the repository's shared error vocabulary and a fixed,
/// non-sensitive explanation. No URL, token or signature may enter this type.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub(crate) struct UpdateError {
    code: Code,
    detail: &'static str,
}

impl UpdateError {
    fn new(code: Code, detail: &'static str) -> Self {
        Self { code, detail }
    }

    pub(crate) fn code(self) -> Code {
        self.code
    }

    pub(crate) fn detail(self) -> &'static str {
        self.detail
    }
}

impl fmt::Display for UpdateError {
    fn fmt(&self, formatter: &mut fmt::Formatter<'_>) -> fmt::Result {
        write!(formatter, "{}: {}", self.code, self.detail)
    }
}

impl std::error::Error for UpdateError {}

/// The only release channel this client understands: macOS stable `0.1.x`.
#[derive(Clone, Copy, Debug, PartialEq, Eq, PartialOrd, Ord)]
pub(crate) struct Version {
    patch: u64,
}

impl Version {
    pub(crate) fn stable(patch: u64) -> Self {
        Self { patch }
    }

    fn parse_tag(tag: &str) -> Result<Self, UpdateError> {
        let digits = tag.strip_prefix(STABLE_TAG_PREFIX).ok_or_else(|| {
            UpdateError::new(
                Code::SourceInvalid,
                "release tag is not a formal stable tag",
            )
        })?;
        Self::parse_digits(digits)
    }

    fn parse_manifest_version(value: &str) -> Result<Self, UpdateError> {
        let digits = value.strip_prefix(STABLE_VERSION_PREFIX).ok_or_else(|| {
            UpdateError::new(
                Code::ReleaseManifestInvalid,
                "release manifest version is not stable 0.1.x",
            )
        })?;
        Self::parse_digits(digits).map_err(|_| {
            UpdateError::new(
                Code::ReleaseManifestInvalid,
                "release manifest version is not stable 0.1.x",
            )
        })
    }

    fn parse_digits(digits: &str) -> Result<Self, UpdateError> {
        if digits.is_empty()
            || digits.len() > 20
            || (digits.len() > 1 && digits.starts_with('0'))
            || !digits.bytes().all(|byte| byte.is_ascii_digit())
        {
            return Err(UpdateError::new(
                Code::SourceInvalid,
                "release version is not a decimal stable version",
            ));
        }
        digits
            .parse::<u64>()
            .map(|patch| Self { patch })
            .map_err(|_| {
                UpdateError::new(
                    Code::SourceInvalid,
                    "release version is not a decimal stable version",
                )
            })
    }

    pub(crate) fn tag(self) -> String {
        format!("v{self}")
    }
}

impl fmt::Display for Version {
    fn fmt(&self, formatter: &mut fmt::Formatter<'_>) -> fmt::Result {
        write!(formatter, "{STABLE_VERSION_PREFIX}{}", self.patch)
    }
}

/// A fine-grained read-only GitHub token. It deliberately implements neither
/// `Debug` nor `Display`, and validation rejects anything that could inject a
/// header byte.
pub(crate) struct Token(String);

impl Token {
    pub(crate) fn new(value: impl Into<String>) -> Result<Self, UpdateError> {
        let value = value.into();
        if value.is_empty() {
            return Err(UpdateError::new(
                Code::TokenMissing,
                "authorization token is empty",
            ));
        }
        if value.len() > MAX_TOKEN_BYTES || !value.bytes().all(|byte| byte.is_ascii_graphic()) {
            return Err(UpdateError::new(
                Code::TokenInvalid,
                "authorization token contains invalid bytes",
            ));
        }
        Ok(Self(value))
    }
}

/// The only credential value a transport may put on an API request.
pub(crate) struct Authorization(String);

impl Authorization {
    fn bearer(token: &Token) -> Self {
        Self(format!("Bearer {}", token.0))
    }

    pub(crate) fn header_value(&self) -> &str {
        &self.0
    }
}

/// The two media types this module requests. Asset requests must use the
/// binary media type; a JSON error body is never accepted as an asset.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub(crate) enum Accept {
    Json,
    Binary,
}

impl Accept {
    pub(crate) fn value(self) -> &'static str {
        match self {
            Self::Json => "application/vnd.github+json",
            Self::Binary => "application/octet-stream",
        }
    }
}

pub(crate) struct TransportRequest {
    url: String,
    authorization: Option<Authorization>,
    accept: Accept,
    user_agent: Option<&'static str>,
    timeout: Duration,
}

impl TransportRequest {
    pub(crate) fn new(
        url: impl Into<String>,
        authorization: Option<Authorization>,
        accept: Accept,
        timeout: Duration,
    ) -> Self {
        Self {
            url: url.into(),
            authorization,
            accept,
            user_agent: None,
            timeout,
        }
    }

    /// Mark a GitHub REST API request. GitHub requires a User-Agent on API
    /// requests; the transport adds the fixed updater value. The
    /// unauthenticated release-assets follow-up is not an API request and keeps
    /// its existing headers.
    pub(crate) fn for_github_api(mut self) -> Self {
        self.user_agent = Some(API_USER_AGENT);
        self
    }

    pub(crate) fn url(&self) -> &str {
        &self.url
    }

    pub(crate) fn authorization(&self) -> Option<&Authorization> {
        self.authorization.as_ref()
    }

    pub(crate) fn accept(&self) -> Accept {
        self.accept
    }

    pub(crate) fn user_agent(&self) -> Option<&'static str> {
        self.user_agent
    }

    pub(crate) fn timeout(&self) -> Duration {
        self.timeout
    }
}

/// A response body is pulled by this module, never buffered by the transport.
/// The exact metadata/asset budget is enforced while reading: one byte beyond
/// the budget is requested to detect an overrun, and nothing after it is read.
pub(crate) struct ResponseBody {
    reader: Box<dyn Read + Send>,
}

impl ResponseBody {
    pub(crate) fn from_bytes(bytes: Vec<u8>) -> Self {
        Self {
            reader: Box::new(io::Cursor::new(bytes)),
        }
    }

    pub(crate) fn from_reader(reader: impl Read + Send + 'static) -> Self {
        Self {
            reader: Box::new(reader),
        }
    }
}

impl Read for ResponseBody {
    fn read(&mut self, buffer: &mut [u8]) -> io::Result<usize> {
        self.reader.read(buffer)
    }
}

/// A response whose body still has to be consumed within this module's bound.
pub(crate) struct TransportResponse {
    pub(crate) status: u16,
    pub(crate) location: Option<String>,
    pub(crate) content_type: Option<String>,
    pub(crate) body: ResponseBody,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub(crate) enum TransportError {
    Timeout,
    Connect,
    Io,
}

pub(crate) trait Transport {
    fn get(&self, request: &TransportRequest) -> Result<TransportResponse, TransportError>;
}

/// Real reqwest-backed transport for this module's injected boundary.
///
/// It never follows a redirect itself and it applies the request's own timeout.
/// It uses native TLS trust and never routes requests through a proxy. A
/// request marked as a GitHub API request carries the fixed updater User-Agent;
/// the unauthenticated release-assets follow-up does not. The response is a
/// pull reader so the caller sets the streaming bound. Construct it outside an
/// async runtime: it owns a current-thread runtime and blocks on it for each
/// request and body chunk.
pub(crate) struct ReqwestTransport {
    client: reqwest::Client,
    runtime: std::sync::Arc<tokio::runtime::Runtime>,
}

impl ReqwestTransport {
    pub(crate) fn new() -> Result<Self, UpdateError> {
        let runtime = tokio::runtime::Builder::new_current_thread()
            .enable_all()
            .build()
            .map_err(|_| {
                UpdateError::new(
                    Code::ConnectFailed,
                    "update transport runtime could not be created",
                )
            })?;
        // Building the client needs the runtime's reactor, like every request.
        let client = runtime
            .block_on(async {
                reqwest::Client::builder()
                    .no_proxy()
                    .redirect(reqwest::redirect::Policy::none())
                    .retry(reqwest::retry::never())
                    .build()
            })
            .map_err(|_| {
                UpdateError::new(
                    Code::ConnectFailed,
                    "update transport client could not be created",
                )
            })?;
        Ok(Self {
            client,
            runtime: std::sync::Arc::new(runtime),
        })
    }
}

impl Transport for ReqwestTransport {
    fn get(&self, request: &TransportRequest) -> Result<TransportResponse, TransportError> {
        let mut builder = self
            .client
            .get(request.url())
            .header(reqwest::header::ACCEPT, request.accept().value())
            .timeout(request.timeout());
        if let Some(user_agent) = request.user_agent() {
            builder = builder.header(reqwest::header::USER_AGENT, user_agent);
        }
        if let Some(authorization) = request.authorization() {
            builder = builder.header(reqwest::header::AUTHORIZATION, authorization.header_value());
        }
        let runtime = std::sync::Arc::clone(&self.runtime);
        let response = runtime
            .block_on(async { builder.send().await })
            .map_err(reqwest_failure)?;
        let status = response.status().as_u16();
        let content_type = header(response.headers(), reqwest::header::CONTENT_TYPE);
        let location = header(response.headers(), reqwest::header::LOCATION);
        Ok(TransportResponse {
            status,
            location,
            content_type,
            body: ResponseBody::from_reader(ReqwestBody {
                runtime,
                response,
                chunk: Vec::new(),
                offset: 0,
            }),
        })
    }
}

struct ReqwestBody {
    runtime: std::sync::Arc<tokio::runtime::Runtime>,
    response: reqwest::Response,
    chunk: Vec<u8>,
    offset: usize,
}

impl Read for ReqwestBody {
    fn read(&mut self, buffer: &mut [u8]) -> io::Result<usize> {
        while self.offset == self.chunk.len() {
            match self.runtime.block_on(async { self.response.chunk().await }) {
                Ok(Some(chunk)) => {
                    self.chunk = chunk.to_vec();
                    self.offset = 0;
                }
                Ok(None) => return Ok(0),
                Err(_) => return Err(io::Error::other("update response body could not be read")),
            }
        }
        let length = (self.chunk.len() - self.offset).min(buffer.len());
        buffer[..length].copy_from_slice(&self.chunk[self.offset..self.offset + length]);
        self.offset += length;
        Ok(length)
    }
}

fn header(
    headers: &reqwest::header::HeaderMap,
    name: reqwest::header::HeaderName,
) -> Option<String> {
    headers
        .get(name)
        .and_then(|value| value.to_str().ok())
        .map(str::to_owned)
}

fn reqwest_failure(error: reqwest::Error) -> TransportError {
    if error.is_timeout() {
        TransportError::Timeout
    } else if error.is_connect() {
        TransportError::Connect
    } else {
        TransportError::Io
    }
}

/// One asset identity pinned by the selected release. Only this module creates
/// the values; the fields are available through read-only accessors.
#[derive(Clone, Debug, PartialEq, Eq)]
pub(crate) struct AssetPin {
    id: u64,
    name: String,
    size: u64,
    sha256: String,
}

impl AssetPin {
    pub(crate) fn id(&self) -> u64 {
        self.id
    }

    pub(crate) fn name(&self) -> &str {
        &self.name
    }

    pub(crate) fn size(&self) -> u64 {
        self.size
    }

    pub(crate) fn sha256(&self) -> &str {
        &self.sha256
    }
}

/// The immutable release tuple. A caller cannot construct or retarget it; it
/// is obtained only from `GitHub::discover` and compared again by
/// `GitHub::revalidate` before replacement.
#[derive(Clone, Debug, PartialEq, Eq)]
pub(crate) struct ReleaseTarget {
    release_id: u64,
    tag: String,
    commit: String,
    version: Version,
    team_id: String,
    manifest: AssetPin,
    archive: AssetPin,
    signature: AssetPin,
}

impl ReleaseTarget {
    pub(crate) fn release_id(&self) -> u64 {
        self.release_id
    }

    pub(crate) fn tag(&self) -> &str {
        &self.tag
    }

    pub(crate) fn commit(&self) -> &str {
        &self.commit
    }

    pub(crate) fn version(&self) -> Version {
        self.version
    }

    pub(crate) fn team_id(&self) -> &str {
        &self.team_id
    }

    pub(crate) fn manifest(&self) -> &AssetPin {
        &self.manifest
    }

    pub(crate) fn archive(&self) -> &AssetPin {
        &self.archive
    }

    pub(crate) fn signature(&self) -> &AssetPin {
        &self.signature
    }
}

/// Open both descriptors relative to the validated directory, then remove the
/// name before any body is read. The writer is never handed to the caller.
fn open_private_archive(staging: &File) -> io::Result<(File, File)> {
    let denied = || io::Error::from(io::ErrorKind::PermissionDenied);
    let dir = staging.metadata()?;
    if !dir.is_dir() || !private_mode(&dir, 0o700) || !no_extended_acl(staging) {
        return Err(denied());
    }
    let parent = staging.as_raw_fd();
    let mut stat = MaybeUninit::<libc::statfs>::uninit();
    if unsafe { libc::fstatfs(parent, stat.as_mut_ptr()) } != 0 {
        return Err(io::Error::last_os_error());
    }
    let flags = unsafe { stat.assume_init() }.f_flags;
    if flags & (libc::MNT_LOCAL | libc::MNT_IGNORE_OWNERSHIP) as u32 != libc::MNT_LOCAL as u32 {
        return Err(denied());
    }

    let name = c"archive.part";
    let open = |flags| {
        let fd = unsafe {
            libc::openat(
                parent,
                name.as_ptr(),
                flags | libc::O_NOFOLLOW | libc::O_CLOEXEC | libc::O_NONBLOCK,
                0o600 as libc::c_int,
            )
        };
        if fd < 0 {
            return Err(io::Error::last_os_error());
        }
        Ok(unsafe { File::from_raw_fd(fd) })
    };
    let writer = open(libc::O_WRONLY | libc::O_CREAT | libc::O_EXCL)?;
    let reader = open(libc::O_RDONLY);
    if unsafe { libc::unlinkat(parent, name.as_ptr(), 0) } != 0 {
        return Err(io::Error::last_os_error());
    }
    let reader = reader?;
    let written = writer.metadata()?;
    let read = reader.metadata()?;
    if !written.is_file()
        || !private_mode(&written, 0o600)
        || written.nlink() != 0
        || (written.dev(), written.ino()) != (read.dev(), read.ino())
        || !no_extended_acl(&writer)
    {
        return Err(denied());
    }
    Ok((writer, reader))
}

fn private_mode(metadata: &Metadata, mode: u32) -> bool {
    metadata.uid() == unsafe { libc::geteuid() } && metadata.mode() & 0o7777 == mode
}

fn no_extended_acl(file: &File) -> bool {
    // Darwin ACLs can grant access that the POSIX mode denies. Accept only a
    // confirmed absence of an ACL, not any ACL entry or an inspection error.
    const ACL_TYPE_EXTENDED: libc::c_int = 0x100;
    extern "C" {
        fn acl_get_fd_np(fd: libc::c_int, kind: libc::c_int) -> *mut libc::c_void;
        fn acl_free(acl: *mut libc::c_void) -> libc::c_int;
    }
    unsafe {
        *libc::__error() = 0;
        let acl = acl_get_fd_np(file.as_raw_fd(), ACL_TYPE_EXTENDED);
        if acl.is_null() {
            return *libc::__error() == libc::ENOENT;
        }
        acl_free(acl);
    }
    false
}

/// The downloaded tuple for exactly one pinned target. The read-only archive
/// is still untrusted until the caller verifies the signature and app bundle.
pub(crate) struct DownloadedUpdate {
    target: ReleaseTarget,
    archive: File,
    signature: Vec<u8>,
}

impl DownloadedUpdate {
    /// The archive descriptor is positioned at the start for verification.
    pub(crate) fn into_parts(self) -> (ReleaseTarget, File, Vec<u8>) {
        (self.target, self.archive, self.signature)
    }
}

pub(crate) struct GitHub<T> {
    transport: T,
    token: Token,
    installed: Version,
}

impl<T: Transport> GitHub<T> {
    pub(crate) fn new(transport: T, token: Token, installed: Version) -> Self {
        Self {
            transport,
            token,
            installed,
        }
    }

    /// Select the current stable release and freeze its identity, manifest and
    /// updater asset pins. A release that is not strictly newer than the
    /// installed version is refused rather than offered as an update.
    pub(crate) fn discover(&self) -> Result<ReleaseTarget, UpdateError> {
        let latest = self.latest_release()?;
        if latest.version <= self.installed {
            return Err(UpdateError::new(
                Code::SourceInvalid,
                "release is not newer than the installed version",
            ));
        }
        self.resolve_latest(latest)
    }

    /// Fetch the pinned archive and signature by asset ID, verifying the
    /// manifest size and digest of each before returning them. The archive is
    /// streamed into an unlinked private file; the signature stays in memory.
    /// The caller must supply an opened, trusted, per-download staging
    /// directory: mode 0700, owned by the effective UID, no ACL, on a local
    /// filesystem that enforces ownership. No path to that directory is reused.
    pub(crate) fn download(
        &self,
        target: &ReleaseTarget,
        staging: &File,
    ) -> Result<DownloadedUpdate, UpdateError> {
        if target.version <= self.installed || target.team_id != TEAM_ID {
            return Err(UpdateError::new(
                Code::SourceInvalid,
                "download target is no longer valid for this client",
            ));
        }
        let mut archive = self.fetch_asset_file(
            target.archive.id,
            target.archive.size,
            MAX_ARCHIVE_BYTES,
            Code::BundleMismatch,
            staging,
        )?;
        if sha256_file(&mut archive)? != target.archive.sha256 {
            return Err(UpdateError::new(
                Code::BundleMismatch,
                "archive digest does not match the release manifest",
            ));
        }
        if !gzip_framed(&archive)? {
            return Err(UpdateError::new(
                Code::BundleMismatch,
                "archive is not a gzip stream",
            ));
        }
        archive
            .rewind()
            .map_err(|_| UpdateError::new(Code::Io, "downloaded archive could not be rewound"))?;
        let signature = self.fetch_asset_bytes(
            target.signature.id,
            target.signature.size,
            MAX_SIGNATURE_BYTES,
            Code::SignatureInvalid,
        )?;
        if sha256_hex(&signature) != target.signature.sha256 {
            return Err(UpdateError::new(
                Code::SignatureInvalid,
                "signature digest does not match the release manifest",
            ));
        }
        if !signature_envelope(&signature) {
            return Err(UpdateError::new(
                Code::SignatureInvalid,
                "signature asset is not a minisign envelope",
            ));
        }
        Ok(DownloadedUpdate {
            target: target.clone(),
            archive,
            signature,
        })
    }

    /// Re-read the stable pointer and the complete release tuple immediately
    /// before replacement. The pointer is read once before the tuple and again
    /// as the final request, so a concurrent retarget cannot be hidden by the
    /// first snapshot. Any change, including a newer release, is reported as
    /// `SourceChanged`; this method never silently selects another release.
    pub(crate) fn revalidate(&self, target: &ReleaseTarget) -> Result<(), UpdateError> {
        if target.version <= self.installed {
            return Err(UpdateError::new(
                Code::SourceInvalid,
                "release is not newer than the installed version",
            ));
        }
        let latest = self.latest_release()?;
        let current = self.resolve_latest(latest.clone())?;
        if &current != target {
            return Err(UpdateError::new(
                Code::SourceChanged,
                "stable release changed before installation",
            ));
        }
        if self.latest_release()? != latest {
            return Err(UpdateError::new(
                Code::SourceChanged,
                "stable release changed while it was revalidated",
            ));
        }
        Ok(())
    }

    fn latest_release(&self) -> Result<Release, UpdateError> {
        let raw: RawRelease = self.get_json(
            &format!("{API_ROOT}/releases/latest"),
            MAX_RELEASE_JSON,
            Code::TokenInvalid,
        )?;
        Release::parse(raw)
    }

    fn resolve_latest(&self, latest: Release) -> Result<ReleaseTarget, UpdateError> {
        let tagged: RawRelease = self.get_json(
            &format!("{API_ROOT}/releases/tags/{}", latest.tag),
            MAX_RELEASE_JSON,
            Code::SourceInvalid,
        )?;
        let tagged = Release::parse(tagged)?;
        if tagged != latest {
            return Err(UpdateError::new(
                Code::SourceInvalid,
                "latest and tag release identities disagree",
            ));
        }

        let commit = self.resolve_tag_commit(&latest.tag)?;
        let manifest_asset = latest.asset(MANIFEST_NAME)?;
        let archive_name = archive_name(latest.version);
        let archive_asset = latest.asset(&archive_name)?;
        let signature_name = format!("{archive_name}.sig");
        let signature_asset = latest.asset(&signature_name)?;

        let manifest_bytes = self.fetch_asset_bytes(
            manifest_asset.id,
            manifest_asset.size,
            MAX_MANIFEST_BYTES,
            Code::ReleaseManifestInvalid,
        )?;
        let manifest: RawManifest = strict_json(
            &manifest_bytes,
            MAX_MANIFEST_BYTES as usize,
            Code::ReleaseManifestInvalid,
        )?;
        let pins = validate_manifest(
            manifest,
            latest.version,
            &commit,
            &archive_name,
            archive_asset,
            signature_asset,
        )?;

        Ok(ReleaseTarget {
            release_id: latest.id,
            tag: latest.tag.clone(),
            commit,
            version: latest.version,
            team_id: TEAM_ID.to_owned(),
            manifest: AssetPin {
                id: manifest_asset.id,
                name: manifest_asset.name.clone(),
                size: manifest_asset.size,
                sha256: sha256_hex(&manifest_bytes),
            },
            archive: AssetPin {
                id: archive_asset.id,
                name: archive_asset.name.clone(),
                size: archive_asset.size,
                sha256: pins.archive_sha256,
            },
            signature: AssetPin {
                id: signature_asset.id,
                name: signature_asset.name.clone(),
                size: signature_asset.size,
                sha256: pins.signature_sha256,
            },
        })
    }

    fn resolve_tag_commit(&self, tag: &str) -> Result<String, UpdateError> {
        let reference: RawGitRef = self.get_json(
            &format!("{API_ROOT}/git/ref/tags/{tag}"),
            MAX_GIT_JSON,
            Code::SourceInvalid,
        )?;
        if reference.reference != format!("refs/tags/{tag}") || !valid_sha(&reference.object.sha) {
            return Err(UpdateError::new(
                Code::SourceInvalid,
                "tag reference does not name the selected release",
            ));
        }

        let mut object = reference.object;
        let mut depth = 0;
        while object.kind == "tag" {
            if depth == MAX_TAG_DEPTH {
                return Err(UpdateError::new(
                    Code::SourceInvalid,
                    "annotated tag nesting is too deep",
                ));
            }
            depth += 1;
            let requested = object.sha.clone();
            let annotated: RawAnnotatedTag = self.get_json(
                &format!("{API_ROOT}/git/tags/{requested}"),
                MAX_GIT_JSON,
                Code::SourceInvalid,
            )?;
            // The response must be the exact tag object that was requested. The
            // tag's own name is not constrained: nested annotated tags may carry
            // a name other than the selected ref.
            if annotated.sha != requested || !valid_sha(&annotated.object.sha) {
                return Err(UpdateError::new(
                    Code::SourceInvalid,
                    "annotated tag does not match the requested tag object",
                ));
            }
            object = annotated.object;
        }
        if object.kind != "commit" {
            return Err(UpdateError::new(
                Code::SourceInvalid,
                "tag does not resolve to a commit",
            ));
        }
        Ok(object.sha)
    }

    fn get_json<D: DeserializeOwned>(
        &self,
        url: &str,
        limit: usize,
        not_found: Code,
    ) -> Result<D, UpdateError> {
        let response = self
            .transport
            .get(
                &TransportRequest::new(
                    url,
                    Some(Authorization::bearer(&self.token)),
                    Accept::Json,
                    METADATA_TIMEOUT,
                )
                .for_github_api(),
            )
            .map_err(transport_failure)?;
        if response.status != 200 {
            return Err(api_status_error(response.status, not_found));
        }
        if !response
            .content_type
            .as_deref()
            .is_some_and(is_json_content_type)
        {
            return Err(UpdateError::new(
                Code::Protocol,
                "metadata response is not a JSON document",
            ));
        }
        let body = read_bounded(response.body, limit)?;
        strict_json(&body, limit, Code::Protocol)
    }

    fn fetch_asset_bytes(
        &self,
        id: u64,
        size: u64,
        limit: u64,
        mismatch: Code,
    ) -> Result<Vec<u8>, UpdateError> {
        if size == 0 || size > limit {
            return Err(UpdateError::new(
                Code::TooLarge,
                "asset exceeds its size bound",
            ));
        }
        let response = self.get_asset_api(id)?;
        reject_json_asset(&response)?;
        let body = read_bounded(response.body, limit as usize)?;
        if body.len() as u64 != size {
            return Err(UpdateError::new(
                mismatch,
                "asset size does not match the pinned release",
            ));
        }
        Ok(body)
    }

    fn fetch_asset_file(
        &self,
        id: u64,
        size: u64,
        limit: u64,
        mismatch: Code,
        staging: &File,
    ) -> Result<File, UpdateError> {
        if size == 0 || size > limit {
            return Err(UpdateError::new(
                Code::TooLarge,
                "asset exceeds its size bound",
            ));
        }
        let (mut writer, reader) = open_private_archive(staging)
            .map_err(|_| UpdateError::new(Code::Io, "private archive could not be staged"))?;
        let response = self.get_asset_api(id)?;
        reject_json_asset(&response)?;
        let written = copy_bounded(response.body, &mut writer, size)?;
        if written != size {
            return Err(UpdateError::new(
                mismatch,
                "asset size does not match the pinned release",
            ));
        }
        Ok(reader)
    }

    fn get_asset_api(&self, id: u64) -> Result<TransportResponse, UpdateError> {
        let response = self
            .transport
            .get(
                &TransportRequest::new(
                    format!("{API_ROOT}/releases/assets/{id}"),
                    Some(Authorization::bearer(&self.token)),
                    Accept::Binary,
                    ASSET_TIMEOUT,
                )
                .for_github_api(),
            )
            .map_err(transport_failure)?;
        match response.status {
            200 => Ok(response),
            302 => {
                let location = response.location.ok_or_else(|| {
                    UpdateError::new(Code::RedirectRefused, "asset redirect has no location")
                })?;
                let target = validate_redirect(&location)?;
                let followed = self
                    .transport
                    .get(&TransportRequest::new(
                        target,
                        None,
                        Accept::Binary,
                        ASSET_TIMEOUT,
                    ))
                    .map_err(transport_failure)?;
                match followed.status {
                    200 => Ok(followed),
                    300..=399 => Err(UpdateError::new(
                        Code::RedirectRefused,
                        "asset redirect must not chain",
                    )),
                    status => Err(asset_follow_status_error(status)),
                }
            }
            300..=399 => Err(UpdateError::new(
                Code::RedirectRefused,
                "asset request returned an unapproved redirect",
            )),
            401 | 403 => Err(UpdateError::new(
                Code::TokenInvalid,
                "asset authorization was rejected",
            )),
            404 => Err(UpdateError::new(
                Code::SourceChanged,
                "pinned asset no longer exists",
            )),
            408 => Err(UpdateError::new(Code::Timeout, "asset request timed out")),
            429 | 500..=599 => Err(UpdateError::new(
                Code::ConnectFailed,
                "asset service is unavailable",
            )),
            _ => Err(UpdateError::new(
                Code::Protocol,
                "asset request returned an unexpected status",
            )),
        }
    }
}

#[derive(Deserialize)]
struct RawRelease {
    id: u64,
    tag_name: String,
    draft: bool,
    prerelease: bool,
    assets: Vec<RawAsset>,
}

#[derive(Deserialize)]
struct RawAsset {
    id: u64,
    name: String,
    size: u64,
    state: String,
}

#[derive(Clone, Debug, PartialEq, Eq)]
struct Release {
    id: u64,
    tag: String,
    version: Version,
    assets: Vec<Asset>,
}

#[derive(Clone, Debug, PartialEq, Eq)]
struct Asset {
    id: u64,
    name: String,
    size: u64,
}

impl Release {
    fn parse(raw: RawRelease) -> Result<Self, UpdateError> {
        if raw.id == 0 || raw.draft || raw.prerelease || raw.assets.len() > MAX_ASSETS {
            return Err(UpdateError::new(
                Code::SourceInvalid,
                "release is not a formal stable release",
            ));
        }
        let version = Version::parse_tag(&raw.tag_name)?;
        let mut names = HashSet::new();
        let mut ids = HashSet::new();
        let mut assets = Vec::with_capacity(raw.assets.len());
        for asset in raw.assets {
            if asset.id == 0
                || !valid_asset_name(&asset.name)
                || asset.state != "uploaded"
                || asset.size == 0
                || !names.insert(asset.name.clone())
                || !ids.insert(asset.id)
            {
                return Err(UpdateError::new(
                    Code::SourceInvalid,
                    "release asset list is incomplete or conflicting",
                ));
            }
            assets.push(Asset {
                id: asset.id,
                name: asset.name,
                size: asset.size,
            });
        }
        assets.sort_by_key(|asset| asset.id);
        Ok(Self {
            id: raw.id,
            tag: raw.tag_name,
            version,
            assets,
        })
    }

    fn asset(&self, name: &str) -> Result<&Asset, UpdateError> {
        let mut matches = self.assets.iter().filter(|asset| asset.name == name);
        let first = matches.next().ok_or_else(|| {
            UpdateError::new(Code::SourceInvalid, "required release asset is missing")
        })?;
        if matches.next().is_some() {
            return Err(UpdateError::new(
                Code::SourceInvalid,
                "required release asset is duplicated",
            ));
        }
        Ok(first)
    }
}

#[derive(Deserialize)]
struct RawGitRef {
    #[serde(rename = "ref")]
    reference: String,
    object: RawGitObject,
}

#[derive(Deserialize)]
struct RawAnnotatedTag {
    sha: String,
    object: RawGitObject,
}

#[derive(Clone, Deserialize)]
struct RawGitObject {
    #[serde(rename = "type")]
    kind: String,
    sha: String,
}

#[derive(Deserialize)]
struct RawManifest {
    schema_version: u64,
    version: String,
    commit: String,
    team_id: String,
    updater: RawUpdater,
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct RawUpdater {
    filename: String,
    sha256: String,
    size: u64,
    signature_filename: String,
    signature_sha256: String,
    platform: String,
}

struct ManifestPins {
    archive_sha256: String,
    signature_sha256: String,
}

fn validate_manifest(
    manifest: RawManifest,
    version: Version,
    commit: &str,
    archive_name: &str,
    archive_asset: &Asset,
    signature_asset: &Asset,
) -> Result<ManifestPins, UpdateError> {
    let invalid = || {
        UpdateError::new(
            Code::ReleaseManifestInvalid,
            "release manifest does not match the selected release",
        )
    };
    if manifest.schema_version != 2
        || Version::parse_manifest_version(&manifest.version)? != version
        || manifest.commit != commit
        || manifest.team_id != TEAM_ID
    {
        return Err(invalid());
    }
    let updater = manifest.updater;
    if updater.platform != PLATFORM
        || updater.filename != archive_name
        || updater.signature_filename != format!("{archive_name}.sig")
        || updater.size == 0
        || updater.size > MAX_ARCHIVE_BYTES
        || archive_asset.size != updater.size
        || signature_asset.size == 0
        || signature_asset.size > MAX_SIGNATURE_BYTES
        || !valid_sha256(&updater.sha256)
        || !valid_sha256(&updater.signature_sha256)
    {
        return Err(invalid());
    }
    Ok(ManifestPins {
        archive_sha256: updater.sha256,
        signature_sha256: updater.signature_sha256,
    })
}

fn archive_name(version: Version) -> String {
    format!("Sluice-{version}-macos-arm64.app.tar.gz")
}

fn valid_asset_name(name: &str) -> bool {
    !name.is_empty()
        && name.len() <= MAX_ASSET_NAME_BYTES
        && name != "."
        && name != ".."
        && !name
            .bytes()
            .any(|byte| byte == b'/' || byte == b'\\' || byte < 0x20 || byte == 0x7f)
}

fn valid_sha(value: &str) -> bool {
    value.len() == 40
        && value
            .bytes()
            .all(|byte| matches!(byte, b'0'..=b'9' | b'a'..=b'f'))
}

fn valid_sha256(value: &str) -> bool {
    value.len() == 64
        && value
            .bytes()
            .all(|byte| matches!(byte, b'0'..=b'9' | b'a'..=b'f'))
}

fn sha256_hex(bytes: &[u8]) -> String {
    sha256_bytes(bytes)
        .iter()
        .map(|byte| format!("{byte:02x}"))
        .collect()
}

fn transport_failure(error: TransportError) -> UpdateError {
    match error {
        TransportError::Timeout => {
            UpdateError::new(Code::Timeout, "update transport request timed out")
        }
        TransportError::Connect => {
            UpdateError::new(Code::ConnectFailed, "update transport could not connect")
        }
        TransportError::Io => UpdateError::new(Code::Io, "update transport failed"),
    }
}

fn api_status_error(status: u16, not_found: Code) -> UpdateError {
    match status {
        300..=399 => UpdateError::new(Code::RedirectRefused, "metadata redirect is not allowed"),
        401 | 403 => UpdateError::new(Code::TokenInvalid, "release authorization was rejected"),
        404 => UpdateError::new(not_found, "release metadata was not found"),
        408 => UpdateError::new(Code::Timeout, "metadata request timed out"),
        429 | 500..=599 => UpdateError::new(Code::ConnectFailed, "release service is unavailable"),
        _ => UpdateError::new(
            Code::Protocol,
            "metadata request returned an unexpected status",
        ),
    }
}

fn asset_follow_status_error(status: u16) -> UpdateError {
    match status {
        404 => UpdateError::new(Code::SourceChanged, "pinned asset no longer exists"),
        408 => UpdateError::new(Code::Timeout, "asset download timed out"),
        429 | 500..=599 => UpdateError::new(Code::ConnectFailed, "asset host is unavailable"),
        _ => UpdateError::new(Code::Protocol, "asset host returned an unexpected status"),
    }
}

/// Read a metadata body to the exact limit. One byte beyond the limit is
/// requested to detect an overrun, and the rest of the stream is never pulled.
fn read_bounded(mut body: ResponseBody, limit: usize) -> Result<Vec<u8>, UpdateError> {
    let mut bytes = Vec::new();
    body.by_ref()
        .take(limit as u64 + 1)
        .read_to_end(&mut bytes)
        .map_err(|_| UpdateError::new(Code::Io, "response body could not be read"))?;
    if bytes.len() > limit {
        return Err(UpdateError::new(
            Code::TooLarge,
            "response exceeds its bound",
        ));
    }
    Ok(bytes)
}

/// Stream an asset into an already-open private file, pulling at most the
/// pinned size plus one byte. The returned count is the number of bytes read.
fn copy_bounded(
    mut body: ResponseBody,
    file: &mut File,
    expected: u64,
) -> Result<u64, UpdateError> {
    let io_error = || UpdateError::new(Code::Io, "asset body could not be stored");
    let mut limited = body.by_ref().take(expected.saturating_add(1));
    let mut buffer = [0u8; 64 * 1024];
    let mut copied = 0u64;
    loop {
        let read = limited.read(&mut buffer).map_err(|_| io_error())?;
        if read == 0 {
            break;
        }
        file.write_all(&buffer[..read]).map_err(|_| io_error())?;
        copied += read as u64;
        if copied > expected {
            break;
        }
    }
    Ok(copied)
}

fn reject_json_asset(response: &TransportResponse) -> Result<(), UpdateError> {
    if response
        .content_type
        .as_deref()
        .is_some_and(is_json_content_type)
    {
        return Err(UpdateError::new(
            Code::Protocol,
            "binary asset request returned a JSON document",
        ));
    }
    Ok(())
}

fn is_json_content_type(value: &str) -> bool {
    let essence = value
        .split(';')
        .next()
        .unwrap_or_default()
        .trim()
        .to_ascii_lowercase();
    essence == "application/json" || essence.ends_with("+json")
}

fn gzip_framed(file: &File) -> Result<bool, UpdateError> {
    let mut magic = [0u8; 2];
    match file.read_exact_at(&mut magic, 0) {
        Ok(()) => Ok(magic == GZIP_MAGIC),
        Err(error) if error.kind() == io::ErrorKind::UnexpectedEof => Ok(false),
        Err(_) => Err(UpdateError::new(
            Code::Io,
            "downloaded archive could not be read",
        )),
    }
}

fn signature_envelope(bytes: &[u8]) -> bool {
    if bytes.is_empty()
        || bytes.len() > MAX_SIGNATURE_BYTES as usize
        || !bytes.len().is_multiple_of(4)
        || !bytes
            .iter()
            .all(|byte| byte.is_ascii_alphanumeric() || matches!(byte, b'+' | b'/' | b'='))
    {
        return false;
    }
    let Ok(text) = STANDARD.decode(bytes) else {
        return false;
    };
    text.is_ascii()
        && text.len() >= SIGNATURE_BOX_PREFIX.len()
        && text.starts_with(SIGNATURE_BOX_PREFIX)
}

fn sha256_file(file: &mut File) -> Result<String, UpdateError> {
    sha256_reader(file)
        .map_err(|_| UpdateError::new(Code::Io, "downloaded archive digest could not be computed"))
}

/// Only one hop is allowed, only from the fixed API asset request, and only to
/// the exact HTTPS release-assets host on port 443 with no user information.
fn validate_redirect(location: &str) -> Result<String, UpdateError> {
    let refused = || {
        UpdateError::new(
            Code::RedirectRefused,
            "asset redirect target is not allowed",
        )
    };
    if location.is_empty()
        || location.len() > MAX_LOCATION_BYTES
        || location.bytes().any(|byte| byte < 0x20 || byte == 0x7f)
    {
        return Err(refused());
    }
    // Parsing can erase empty userinfo, extra slashes and alternate port or
    // host spellings. Allowlist the raw authority before any normalization.
    let authority = location
        .strip_prefix("https://")
        .and_then(|rest| rest.split(['/', '?', '#']).next())
        .ok_or_else(refused)?;
    if !matches!(authority, REDIRECT_HOST | REDIRECT_AUTHORITY_WITH_PORT) {
        return Err(refused());
    }
    let url = Url::parse(location).map_err(|_| refused())?;
    if url.scheme() != "https"
        || url.host_str() != Some(REDIRECT_HOST)
        || url.port_or_known_default() != Some(443)
        || !url.username().is_empty()
        || url.password().is_some()
        || url.fragment().is_some()
    {
        return Err(refused());
    }
    Ok(url.to_string())
}

fn strict_json<T: DeserializeOwned>(
    raw: &[u8],
    limit: usize,
    code: Code,
) -> Result<T, UpdateError> {
    if raw.is_empty() || raw.len() > limit || !no_duplicate_keys(raw) {
        return Err(UpdateError::new(code, "JSON document is invalid"));
    }
    serde_json::from_slice(raw).map_err(|_| UpdateError::new(code, "JSON document is invalid"))
}

fn no_duplicate_keys(raw: &[u8]) -> bool {
    let mut index = 0;
    scan_value(raw, &mut index, 0).is_some() && {
        skip_ws(raw, &mut index);
        index == raw.len()
    }
}

fn skip_ws(raw: &[u8], index: &mut usize) {
    while matches!(raw.get(*index), Some(b' ' | b'\n' | b'\r' | b'\t')) {
        *index += 1;
    }
}

fn scan_value(raw: &[u8], index: &mut usize, depth: usize) -> Option<()> {
    if depth > MAX_JSON_DEPTH {
        return None;
    }
    skip_ws(raw, index);
    match *raw.get(*index)? {
        b'{' => {
            *index += 1;
            skip_ws(raw, index);
            let mut keys = HashSet::new();
            if raw.get(*index) == Some(&b'}') {
                *index += 1;
                return Some(());
            }
            loop {
                skip_ws(raw, index);
                let key = scan_key(raw, index)?;
                if !keys.insert(key) {
                    return None;
                }
                skip_ws(raw, index);
                if raw.get(*index) != Some(&b':') {
                    return None;
                }
                *index += 1;
                scan_value(raw, index, depth + 1)?;
                skip_ws(raw, index);
                match raw.get(*index)? {
                    b',' => *index += 1,
                    b'}' => {
                        *index += 1;
                        return Some(());
                    }
                    _ => return None,
                }
            }
        }
        b'[' => {
            *index += 1;
            skip_ws(raw, index);
            if raw.get(*index) == Some(&b']') {
                *index += 1;
                return Some(());
            }
            loop {
                scan_value(raw, index, depth + 1)?;
                skip_ws(raw, index);
                match raw.get(*index)? {
                    b',' => *index += 1,
                    b']' => {
                        *index += 1;
                        return Some(());
                    }
                    _ => return None,
                }
            }
        }
        b'"' => {
            scan_string(raw, index)?;
            Some(())
        }
        b't' => scan_literal(raw, index, b"true"),
        b'f' => scan_literal(raw, index, b"false"),
        b'n' => scan_literal(raw, index, b"null"),
        b'-' | b'0'..=b'9' => scan_number(raw, index),
        _ => None,
    }
}

fn scan_key(raw: &[u8], index: &mut usize) -> Option<String> {
    let start = *index;
    scan_string(raw, index)?;
    serde_json::from_slice(&raw[start..*index]).ok()
}

fn scan_string(raw: &[u8], index: &mut usize) -> Option<()> {
    if raw.get(*index) != Some(&b'"') {
        return None;
    }
    *index += 1;
    loop {
        match *raw.get(*index)? {
            b'"' => {
                *index += 1;
                return Some(());
            }
            b'\\' => {
                *index += 1;
                match *raw.get(*index)? {
                    b'"' | b'\\' | b'/' | b'b' | b'f' | b'n' | b'r' | b't' => *index += 1,
                    b'u' => {
                        *index += 1;
                        for _ in 0..4 {
                            if !raw.get(*index)?.is_ascii_hexdigit() {
                                return None;
                            }
                            *index += 1;
                        }
                    }
                    _ => return None,
                }
            }
            byte if byte < 0x20 => return None,
            _ => *index += 1,
        }
    }
}

fn scan_literal(raw: &[u8], index: &mut usize, literal: &[u8]) -> Option<()> {
    let end = index.checked_add(literal.len())?;
    if raw.get(*index..end)? != literal {
        return None;
    }
    *index = end;
    Some(())
}

fn scan_number(raw: &[u8], index: &mut usize) -> Option<()> {
    if raw.get(*index) == Some(&b'-') {
        *index += 1;
    }
    match *raw.get(*index)? {
        b'0' => *index += 1,
        b'1'..=b'9' => {
            *index += 1;
            while matches!(raw.get(*index), Some(b'0'..=b'9')) {
                *index += 1;
            }
        }
        _ => return None,
    }
    if raw.get(*index) == Some(&b'.') {
        *index += 1;
        if !matches!(raw.get(*index), Some(b'0'..=b'9')) {
            return None;
        }
        while matches!(raw.get(*index), Some(b'0'..=b'9')) {
            *index += 1;
        }
    }
    if matches!(raw.get(*index), Some(b'e' | b'E')) {
        *index += 1;
        if matches!(raw.get(*index), Some(b'+' | b'-')) {
            *index += 1;
        }
        if !matches!(raw.get(*index), Some(b'0'..=b'9')) {
            return None;
        }
        while matches!(raw.get(*index), Some(b'0'..=b'9')) {
            *index += 1;
        }
    }
    Some(())
}
