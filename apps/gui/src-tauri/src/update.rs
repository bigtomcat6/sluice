//! Native controller for the in-app macOS client update.
//!
//! One explicit flow is exposed to the WebView: check, status, authorize and
//! install one offer. The release repository, the release tuple, the credential
//! and the install path are fixed natively. The renderer only receives an
//! opaque offer ID for the one in-memory offer it just checked; an unknown or
//! stale ID performs no work.
//!
//! The checked-in updater public key is the whole enable switch. While it is
//! empty (or not a valid key) every operation reports `disabled` before reading
//! a credential, creating a staging directory, writing intent state or touching
//! an App. This is deliberate: a release that has not provisioned a pinned key
//! must never prompt for a private token or move an App.
//!
//! The execution order is fixed and native-only:
//! download the pinned release assets, verify and stage the signed App,
//! revalidate the same stable release immediately before the durable exchange,
//! replace the installed App through the reviewed transaction, durably record
//! the restart request, then reopen exactly the installed bundle path and use
//! the existing GUI exit path. The old Core is never stopped here. After the new
//! image actually executes, startup reconciliation may drive the existing
//! Core stop/prepare/start path; that proof and the Core handoff are narrow
//! native gates below so no caller can substitute a path, identity or credential.

use crate::{
    core::CoreManager,
    error::Code,
    manager::{LaunchTarget, ManagerStatus, OperationId, Revision},
    settings::SettingsStore,
};
use serde::Serialize;
use std::{
    ffi::OsStr,
    fs::{self, File},
    future::Future,
    os::unix::fs::{DirBuilderExt, MetadataExt},
    path::{Path, PathBuf},
    pin::Pin,
    sync::{Arc, Mutex, MutexGuard},
    time::{Duration, Instant},
};
use tauri::{AppHandle, Manager};

// The update building blocks deliberately stay out of `main.rs` until this
// controller composes them. Some public(crate) verification helpers are only
// reachable from the dedicated fixture targets, so keep this module tree
// warning-clean without changing those reviewed boundaries.
#[allow(dead_code)]
mod authorization;
#[allow(dead_code)]
mod bundle;
mod core_switch;
#[allow(dead_code)]
mod extract;
#[allow(dead_code)]
mod github;
#[allow(dead_code)]
mod install;
#[allow(dead_code)]
mod intent;
#[allow(dead_code)]
mod keychain;
#[allow(dead_code)]
mod prepare;
#[allow(dead_code)]
mod signature;
#[allow(dead_code)]
mod transaction;
mod trusted_key;

use authorization::Outcome;
use github::{GitHub, ReleaseTarget, Token, UpdateError, Version};
use intent::{IntentStore, ReconcileOutcome as Reconcile};
use transaction::{ReplaceRefusal, ReplaceResult};

/// The states the renderer may display. Nothing else is serialized.
#[derive(Clone, Copy, Debug, PartialEq, Eq, Serialize)]
#[serde(rename_all = "snake_case")]
pub enum State {
    Disabled,
    AuthorizationRequired,
    Current,
    Available,
    Installing,
    RestartPending,
    Activated,
    RecoveryRequired,
    Error,
}

/// The optional state of the built-in Core once the new App image is proven.
/// `WaitingIdle` is the initial `activated` projection while the fresh
/// activation waiter runs; that waiter is bounded and never leaves this state
/// forever. `Switching` is constructed by the sibling Core handoff once it
/// reports that the existing Core has actually entered its stop/prepare/start
/// window; the closed gate below never fabricates it.
#[allow(dead_code)]
#[derive(Clone, Copy, Debug, PartialEq, Eq, Serialize)]
#[serde(rename_all = "snake_case")]
pub enum CoreState {
    WaitingIdle,
    Switching,
    Updated,
    Unchanged,
    Failed,
}

/// The complete status DTO. `version`, `offer_id` and `core` are omitted when
/// they do not apply; no credential, URL or signature ever enters this type.
/// `startup_pending` is a read-only observation of the bounded startup
/// reconciliation, so the renderer can keep reading until the first proof
/// settles instead of caching a pre-proof `current` forever.
#[derive(Clone, Debug, PartialEq, Eq, Serialize)]
pub struct Status {
    pub(crate) state: State,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub(crate) version: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub(crate) offer_id: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub(crate) core: Option<CoreState>,
    #[serde(skip_serializing_if = "is_false")]
    pub(crate) startup_pending: bool,
}

fn is_false(value: &bool) -> bool {
    !*value
}

impl Status {
    fn state(state: State) -> Self {
        Self {
            state,
            version: None,
            offer_id: None,
            core: None,
            startup_pending: false,
        }
    }

    fn version(state: State, version: impl Into<String>) -> Self {
        Self {
            state,
            version: Some(version.into()),
            offer_id: None,
            core: None,
            startup_pending: false,
        }
    }

    /// Stored statuses never carry the read-only startup projection; `snapshot`
    /// overlays it from the shared pending flag.
    fn full(
        state: State,
        version: Option<String>,
        offer_id: Option<String>,
        core: Option<CoreState>,
    ) -> Self {
        Self {
            state,
            version,
            offer_id,
            core,
            startup_pending: false,
        }
    }
}

/// A fixed, non-sensitive controller failure. The numeric detail never carries
/// a token, URL, response body or signature.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub(crate) struct Failure {
    code: Code,
    recovery: bool,
}

impl Failure {
    fn new(code: Code) -> Self {
        Self {
            code,
            recovery: false,
        }
    }

    fn recovery(code: Code) -> Self {
        Self {
            code,
            recovery: true,
        }
    }

    pub(crate) fn code(self) -> Code {
        self.code
    }

    pub(crate) fn is_recovery(self) -> bool {
        self.recovery
    }
}

/// The one-off release facts produced by a native check.
#[derive(Clone)]
pub(crate) enum Discovery<T> {
    /// No credential exists yet; native secure input is the only next step.
    AuthorizationRequired,
    /// The installed stable version is already current.
    Current,
    /// One exact release tuple may be offered.
    Available { target: T, version: String },
}

/// What the existing Core stop/prepare/start path established. All variants
/// are fixed controller outcomes; `WaitingIdle` is retained only for the
/// activation status vocabulary and is no longer produced by the fresh
/// activation waiter.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub(crate) enum CoreResult {
    Updated,
    Unchanged,
    #[allow(dead_code)]
    WaitingIdle,
}

/// The durable replacement evidence a successful install returns.
#[derive(Clone, Debug)]
pub(crate) struct Replacement {
    pub(crate) install_path: PathBuf,
    pub(crate) operation_id: String,
    pub(crate) revision: u64,
}

type CoreFuture<'a> = Pin<Box<dyn Future<Output = Result<CoreResult, Failure>> + Send + 'a>>;

/// The narrow native boundary the controller composes.
///
/// The default production implementation below uses the reviewed download,
/// verification, transaction and install entries. The executing-image proof
/// and existing-only Core handoff are separate native gates.
pub(crate) trait Session: Send + Sync + 'static {
    type Target: PartialEq + Send + 'static;
    type Download: Send + 'static;
    type Prepared: Send + 'static;

    fn installed(&self) -> Result<Version, Failure>;
    fn discover(&self, installed: Version) -> Result<Discovery<Self::Target>, Failure>;
    fn download(&self, target: &Self::Target) -> Result<Self::Download, Failure>;
    fn prepare(&self, download: Self::Download) -> Result<Self::Prepared, Failure>;
    fn replace(
        &self,
        prepared: Self::Prepared,
        target: &Self::Target,
        operation_id: &str,
        store: &IntentStore,
    ) -> Result<Replacement, Failure>;
    fn record_restart(&self, replacement: &Replacement, store: &IntentStore)
        -> Result<(), Failure>;
    fn reopen(&self, path: &Path) -> Result<(), Failure>;
    fn reconcile(&self, store: &IntentStore) -> Result<Reconcile, ReplaceRefusal>;
    fn finish_core(&self) -> CoreFuture<'_>;
}

struct Offer<T> {
    id: String,
    target: T,
    version: String,
}

struct Shared<T> {
    status: Status,
    offer: Option<Offer<T>>,
    startup_pending: bool,
}

/// The managed updater state. One session, one intent store and at most one
/// in-memory offer exist for the lifetime of the App process.
pub(crate) struct Updater<S: Session> {
    session: S,
    store: IntentStore,
    enabled: bool,
    operation: tokio::sync::Mutex<()>,
    shared: Mutex<Shared<S::Target>>,
}

impl<S: Session> Updater<S> {
    fn new(session: S, store: IntentStore, enabled: bool, startup_pending: bool) -> Self {
        Self {
            session,
            store,
            enabled,
            operation: tokio::sync::Mutex::new(()),
            shared: Mutex::new(Shared {
                status: Status::state(if enabled {
                    State::Current
                } else {
                    State::Disabled
                }),
                offer: None,
                startup_pending,
            }),
        }
    }

    pub(crate) fn enabled(&self) -> bool {
        self.enabled
    }

    fn lock(&self) -> Result<MutexGuard<'_, Shared<S::Target>>, Code> {
        self.shared.lock().map_err(|_| Code::Io)
    }

    fn snapshot(&self) -> Result<Status, Code> {
        let shared = self.lock()?;
        // The pending flag is a read-only projection of the bounded startup
        // reconciliation; stored statuses never carry it.
        let mut status = shared.status.clone();
        status.startup_pending = shared.startup_pending;
        Ok(status)
    }

    fn begin_operation(&self) -> Result<tokio::sync::MutexGuard<'_, ()>, Code> {
        let guard = self
            .operation
            .try_lock()
            .map_err(|_| Code::TransactionBusy)?;
        if self.lock()?.startup_pending {
            return Err(Code::TransactionBusy);
        }
        Ok(guard)
    }

    fn set_status(&self, status: Status) -> Result<Status, Code> {
        self.lock()?.status = status.clone();
        Ok(status)
    }

    fn fail(&self, failure: Failure) -> Code {
        if let Ok(mut shared) = self.shared.lock() {
            shared.offer = None;
            shared.status = Status::state(if failure.is_recovery() {
                State::RecoveryRequired
            } else {
                State::Error
            });
        }
        failure.code()
    }

    pub(crate) fn status(&self) -> Result<Status, Code> {
        self.snapshot()
    }

    /// Check the fixed stable channel once. A missing credential is reported
    /// as `authorization_required` and never opens a prompt or reads an
    /// environment variable; only the explicit authorize action may prompt.
    pub(crate) fn check(&self) -> Result<Status, Code> {
        if !self.enabled {
            return self.snapshot();
        }
        let _operation = self.begin_operation()?;
        let status = self.snapshot()?;
        if matches!(
            status.state,
            State::RecoveryRequired | State::RestartPending
        ) {
            return Ok(status);
        }
        self.checked()
    }

    fn checked(&self) -> Result<Status, Code> {
        if let Err(failure) = self.try_check() {
            return Err(self.fail(failure));
        }
        self.snapshot()
    }

    fn try_check(&self) -> Result<(), Failure> {
        let installed = self.session.installed()?;
        match self.session.discover(installed)? {
            Discovery::AuthorizationRequired => {
                self.clear_offer()?;
                self.set_status(Status::state(State::AuthorizationRequired))
                    .map_err(|_| Failure::new(Code::Io))?;
            }
            Discovery::Current => {
                self.clear_offer()?;
                self.set_status(Status::version(State::Current, installed.to_string()))
                    .map_err(|_| Failure::new(Code::Io))?;
            }
            Discovery::Available { target, version } => {
                let offer_id = self.confirm_offer(target, &version)?;
                self.set_status(Status::full(
                    State::Available,
                    Some(version),
                    Some(offer_id),
                    None,
                ))
                .map_err(|_| Failure::new(Code::Io))?;
            }
        }
        Ok(())
    }

    fn clear_offer(&self) -> Result<(), Failure> {
        self.lock().map_err(|_| Failure::new(Code::Io))?.offer = None;
        Ok(())
    }

    fn confirm_offer(&self, target: S::Target, version: &str) -> Result<String, Failure> {
        let mut shared = self.lock().map_err(|_| Failure::new(Code::Io))?;
        if let Some(existing) = shared.offer.as_ref() {
            if existing.target == target && existing.version == version {
                return Ok(existing.id.clone());
            }
        }
        let id = random_hex()?;
        shared.offer = Some(Offer {
            id: id.clone(),
            target,
            version: version.to_owned(),
        });
        Ok(id)
    }

    /// Native prompt and fixed-item Keychain storage. The returned credential is
    /// never serialized or logged; after it is stored the same check runs again.
    fn authorize(&self, prompt: impl FnOnce() -> Result<Outcome, Failure>) -> Result<Status, Code> {
        if !self.enabled {
            return self.snapshot();
        }
        let _operation = self.begin_operation()?;
        let status = self.snapshot()?;
        if status.state != State::AuthorizationRequired {
            return Ok(status);
        }
        match prompt().map_err(Failure::code)? {
            Outcome::Cancelled => Ok(status),
            Outcome::Stored => self.checked(),
        }
    }

    /// Install exactly the one offer this process issued. An unknown or stale
    /// ID is refused before any download, credential read or filesystem write.
    pub(crate) fn install(&self, offer_id: &str) -> Result<Status, Code> {
        if !self.enabled {
            return self.snapshot();
        }
        if !valid_offer_id(offer_id) {
            return Err(Code::InvalidRequest);
        }
        let _operation = self.begin_operation()?;
        let offer = {
            let mut shared = self.lock().map_err(|_| Code::Io)?;
            let Some(current) = shared.offer.as_ref() else {
                return Err(Code::InvalidRequest);
            };
            if current.id != offer_id {
                // Ignore unauthorized IDs without consuming the issued slot.
                return Err(Code::InvalidRequest);
            }
            let offer = shared.offer.take().expect("checked offer exists");
            shared.status = Status::full(
                State::Installing,
                Some(offer.version.clone()),
                Some(offer.id.clone()),
                None,
            );
            offer
        };
        let version = offer.version.clone();
        let operation_id = match random_hex() {
            Ok(value) => value,
            Err(failure) => return Err(self.fail(failure)),
        };
        let run = || -> Result<(), Failure> {
            let download = self.session.download(&offer.target)?;
            let prepared = self.session.prepare(download)?;
            let replacement =
                self.session
                    .replace(prepared, &offer.target, &operation_id, &self.store)?;
            // From here the durable exchange happened; never issue a new offer
            // if restart recording or relaunch fails.
            self.session
                .record_restart(&replacement, &self.store)
                .and_then(|()| self.session.reopen(&replacement.install_path))
                .map_err(|failure| Failure::recovery(failure.code()))
        };
        match run() {
            Ok(()) => self.set_status(Status::version(State::RestartPending, version)),
            Err(failure) => Err(self.fail(failure)),
        }
    }

    /// Startup reconciliation. Only a signed executing-image proof may advance
    /// `restart_pending` to `activated`, and only then may the existing Core
    /// path run. Retry only contention before the intent lock was acquired.
    async fn resume(self: &Arc<Self>) {
        if !self.enabled {
            return;
        }
        let _operation = self.operation.lock().await;
        if !self.lock().is_ok_and(|shared| shared.startup_pending) {
            return;
        }
        let mut retries = 4;
        let activated = loop {
            let updater = self.clone();
            match tauri::async_runtime::spawn_blocking(move || updater.reconcile()).await {
                Ok(Some(activated)) => break activated,
                Ok(None) if retries > 0 => {
                    retries -= 1;
                    tokio::time::sleep(Duration::from_millis(200)).await;
                }
                Ok(None) => {
                    self.fail(Failure::recovery(Code::TransactionBusy));
                    break false;
                }
                Err(_) => {
                    self.fail(Failure::recovery(Code::Io));
                    break false;
                }
            }
        };
        {
            let Ok(mut shared) = self.lock() else {
                return;
            };
            shared.startup_pending = false;
        }
        if activated {
            let core = match self.session.finish_core().await {
                Ok(CoreResult::Updated) => CoreState::Updated,
                Ok(CoreResult::Unchanged) => CoreState::Unchanged,
                Ok(CoreResult::WaitingIdle) => CoreState::WaitingIdle,
                Err(_) => CoreState::Failed,
            };
            let _ = self.set_core(core);
        }
    }

    /// `None` is reserved for pre-mutation lock contention; only a fresh
    /// activation returns `Some(true)`.
    fn reconcile(&self) -> Option<bool> {
        let phase = match self.store.inspect() {
            Ok(intent::Inspect::None) => {
                let version = self.session.installed().ok().map(|value| value.to_string());
                let status = match version {
                    Some(version) => Status::version(State::Current, version),
                    None => Status::state(State::Current),
                };
                let _ = self.set_status(status);
                return Some(false);
            }
            Ok(intent::Inspect::Corrupt) => {
                let _ = self.set_status(Status::state(State::RecoveryRequired));
                return Some(false);
            }
            Ok(intent::Inspect::Present(record)) => *record,
            Err(_) => {
                let _ = self.set_status(Status::state(State::RecoveryRequired));
                return Some(false);
            }
        };
        let version = phase.target().version().to_owned();
        if phase.phase() == intent::Phase::Superseded {
            let _ = self.set_status(Status::state(State::Current));
            return Some(false);
        }
        if phase.phase() == intent::Phase::Confirmed {
            // A confirmed intent has no exchange outcome. This process cannot
            // safely continue it without inventing a new operation.
            let _ = self.set_status(Status::full(
                State::RecoveryRequired,
                Some(version),
                None,
                None,
            ));
            return Some(false);
        }
        match self.session.reconcile(&self.store) {
            Ok(Reconcile::Activated) => {
                return Some(
                    self.set_status(Status::full(
                        State::Activated,
                        Some(version),
                        None,
                        Some(CoreState::WaitingIdle),
                    ))
                    .is_ok(),
                );
            }
            Ok(Reconcile::AlreadyActivated) => {
                let _ = self.set_status(Status::version(State::Activated, version));
            }
            Ok(Reconcile::OldStillRunning) => {
                let _ = self.set_status(Status::full(
                    State::RestartPending,
                    Some(version),
                    None,
                    None,
                ));
            }
            Ok(Reconcile::NoIntent | Reconcile::Superseded) => {
                let _ = self.set_status(Status::state(State::Current));
            }
            Ok(
                Reconcile::RecoveryRequired
                | Reconcile::NotYetReplaced
                | Reconcile::UnexpectedBuild
                | Reconcile::WrongInstallPath
                | Reconcile::ReplaceOutcomeUnknown
                | Reconcile::ReplaceNotApplied,
            ) => {
                let _ = self.set_status(Status::full(
                    State::RecoveryRequired,
                    Some(version),
                    None,
                    None,
                ));
            }
            Err(ReplaceRefusal::Intent(intent::IntentError::Busy)) => return None,
            Err(failure) => {
                self.fail(Failure::recovery(failure.code()));
            }
        }
        Some(false)
    }

    fn set_core(&self, core: CoreState) -> Result<(), Code> {
        let mut shared = self.lock()?;
        shared.status.core = Some(core);
        Ok(())
    }
}

impl Updater<NativeSession> {
    /// Production composition. No directory, Keychain item or App is opened
    /// here: an empty or invalid pinned public key is carried as `disabled` and
    /// every entry point returns before those boundaries.
    fn production(app: &AppHandle, config_dir: &Path, allowed: bool) -> Result<Self, Code> {
        let enabled = allowed && pinned_key_is_usable();
        let store = IntentStore::new(config_dir.join("update-intent")).map_err(|_| Code::Io)?;
        Ok(Self::new(
            NativeSession::new(app.clone(), config_dir),
            store,
            enabled,
            enabled,
        ))
    }
}

/// Register the one updater instance after the App's private config directory
/// is known. The empty-pin build still registers the DTO surface so the
/// renderer gets the exact `disabled` status instead of a missing command.
pub(crate) fn manage(
    app: &AppHandle,
    config_dir: &Path,
    allowed: bool,
) -> Result<(), std::io::Error> {
    let updater = Updater::production(app, config_dir, allowed)
        .map_err(|_| std::io::Error::other("updater_invalid"))?;
    app.manage(Arc::new(updater));
    Ok(())
}

/// Reconcile a pending intent after normal Core startup. This does not stop or
/// start anything itself; the activated proof is handled by the native session.
pub(crate) fn resume_in_background(app: AppHandle) {
    let Ok(updater) = native(&app) else {
        return;
    };
    if !updater.enabled() {
        return;
    }
    tauri::async_runtime::spawn(async move {
        let config_dir = updater.session.config_dir.clone();
        // A fresh App may not have saved settings yet. Intent storage only
        // creates its own last component, not the App's config directory.
        let prepared = tauri::async_runtime::spawn_blocking(move || {
            match fs::DirBuilder::new().mode(0o700).create(config_dir) {
                Ok(()) => Ok(()),
                Err(error) if error.kind() == std::io::ErrorKind::AlreadyExists => Ok(()),
                Err(error) => Err(error),
            }
        })
        .await;
        if !matches!(prepared, Ok(Ok(()))) {
            let _ = updater.fail(Failure::recovery(Code::Io));
            if let Ok(mut shared) = updater.lock() {
                shared.startup_pending = false;
            }
            return;
        }
        updater.resume().await;
    });
}

/// The native implementation. The pending gates are deliberately typed
/// closed; the rest is the real reviewed download/verify/replace path.
struct NativeSession {
    app: AppHandle,
    config_dir: PathBuf,
}

impl NativeSession {
    fn new(app: AppHandle, config_dir: &Path) -> Self {
        Self {
            app,
            config_dir: config_dir.to_path_buf(),
        }
    }

    fn release_token(&self) -> Result<Token, Failure> {
        let token = keychain::read(&keychain::LoginKeychain)
            .map_err(|error| Failure::new(error.code()))?
            .ok_or_else(|| Failure::new(Code::TokenMissing))?;
        Token::new(token.expose()).map_err(|error| Failure::new(error.code()))
    }

    fn github(
        installed: Version,
        token: Token,
    ) -> Result<GitHub<github::ReqwestTransport>, Failure> {
        let transport =
            github::ReqwestTransport::new().map_err(|error| Failure::new(error.code()))?;
        Ok(GitHub::new(transport, token, installed))
    }

    fn staging_base(&self) -> Result<PathBuf, Failure> {
        let base = self.config_dir.join("update-staging");
        match fs::DirBuilder::new().mode(0o700).create(&base) {
            Ok(()) => {}
            Err(error) if error.kind() == std::io::ErrorKind::AlreadyExists => {}
            Err(_) => return Err(Failure::new(Code::Io)),
        }
        let metadata = fs::symlink_metadata(&base).map_err(|_| Failure::new(Code::Io))?;
        if !metadata.is_dir()
            || metadata.file_type().is_symlink()
            || metadata.uid() != unsafe { libc::geteuid() }
            || metadata.mode() & 0o077 != 0
        {
            return Err(Failure::new(Code::Io));
        }
        Ok(base)
    }
}

impl Session for NativeSession {
    type Target = ReleaseTarget;
    type Download = NativeDownload;
    type Prepared = (prepare::PreparedUpdate, tempfile::TempDir);

    fn installed(&self) -> Result<Version, Failure> {
        installed_version()
    }

    fn discover(&self, installed: Version) -> Result<Discovery<ReleaseTarget>, Failure> {
        let token = match self.release_token() {
            Ok(token) => token,
            Err(failure) if matches!(failure.code(), Code::TokenMissing | Code::TokenInvalid) => {
                return Ok(Discovery::AuthorizationRequired);
            }
            Err(failure) => return Err(failure),
        };
        let github = Self::github(installed, token)?;
        match github.discover() {
            Ok(target) => Ok(Discovery::Available {
                version: target.version().to_string(),
                target,
            }),
            Err(error) if release_is_current(&error) => Ok(Discovery::Current),
            Err(error) if error.code() == Code::TokenInvalid => {
                Ok(Discovery::AuthorizationRequired)
            }
            Err(error) => Err(Failure::new(error.code())),
        }
    }

    fn download(&self, target: &ReleaseTarget) -> Result<NativeDownload, Failure> {
        let github = Self::github(self.installed()?, self.release_token()?)?;
        let base = self.staging_base()?;
        let staging = tempfile::Builder::new()
            .prefix("sluice-update-")
            .tempdir_in(&base)
            .map_err(|_| Failure::new(Code::Io))?;
        let directory = File::open(staging.path()).map_err(|_| Failure::new(Code::Io))?;
        let downloaded = github
            .download(target, &directory)
            .map_err(|error| Failure::new(error.code()))?;
        Ok(NativeDownload {
            downloaded,
            staging,
        })
    }

    fn prepare(&self, download: NativeDownload) -> Result<Self::Prepared, Failure> {
        let NativeDownload {
            downloaded,
            staging,
        } = download;
        let prepared = prepare::prepare_downloaded_update(downloaded, staging.path())
            .map_err(|error| Failure::new(error.code()))?;
        Ok((prepared, staging))
    }

    fn replace(
        &self,
        (prepared, staging): Self::Prepared,
        target: &ReleaseTarget,
        operation_id: &str,
        store: &IntentStore,
    ) -> Result<Replacement, Failure> {
        if prepared.target() != target {
            return Err(Failure::new(Code::SourceChanged));
        }
        let github = Self::github(self.installed()?, self.release_token()?)?;
        let report =
            transaction::replace_running_app(prepared, operation_id, store, move |candidate| {
                github.revalidate(candidate).map_err(|error| error.code())?;
                // After this point the exchange may move the only old App here.
                let _ = staging.keep();
                Ok(())
            })
            .map_err(refusal_failure)?;
        match report.result() {
            ReplaceResult::Replaced if report.replacement_durable() => Ok(Replacement {
                install_path: report.intent().install_path().to_path_buf(),
                operation_id: report.intent().operation_id().to_owned(),
                revision: report.intent().revision(),
            }),
            ReplaceResult::Replaced => Err(Failure::recovery(Code::TransactionBusy)),
            ReplaceResult::Unsynced { failure }
            | ReplaceResult::Uncertain { failure }
            | ReplaceResult::NotApplied { failure } => Err(Failure::recovery(failure.code())),
        }
    }

    fn record_restart(
        &self,
        replacement: &Replacement,
        store: &IntentStore,
    ) -> Result<(), Failure> {
        transaction::record_restart_requested(
            store,
            &replacement.operation_id,
            replacement.revision,
        )
        .map(|_| ())
        .map_err(refusal_failure)
    }

    fn reopen(&self, path: &Path) -> Result<(), Failure> {
        if !valid_installed_bundle(path) {
            return Err(Failure::new(Code::Unsupported));
        }
        let status = std::process::Command::new("/usr/bin/open")
            .arg("-n")
            .arg(path)
            .stdin(std::process::Stdio::null())
            .stdout(std::process::Stdio::null())
            .stderr(std::process::Stdio::null())
            .status()
            .map_err(|_| Failure::new(Code::OpenUnavailable))?;
        if status.success() {
            Ok(())
        } else {
            Err(Failure::new(Code::OpenUnavailable))
        }
    }

    fn reconcile(&self, store: &IntentStore) -> Result<Reconcile, ReplaceRefusal> {
        // Only transaction::reconcile_running may prove that the signed App
        // image actually executing is the confirmed target. A disk measurement
        // or the install path is not proof.
        transaction::reconcile_running(store)
    }

    fn finish_core(&self) -> CoreFuture<'_> {
        // The executing-image proof already established that this process is
        // the confirmed App. The only handoff is the existing manager Core
        // path; it performs its own read-only eligibility gate before it may
        // stop anything.
        let app = self.app.clone();
        Box::pin(async move {
            tauri::async_runtime::spawn_blocking(move || native_finish_core(&app))
                .await
                .map_err(|_| Failure::new(Code::Io))?
        })
    }
}

/// Run the one existing-only Core handoff after the executing-image proof.
fn native_finish_core(app: &AppHandle) -> Result<CoreResult, Failure> {
    let core = app
        .try_state::<Arc<CoreManager>>()
        .ok_or_else(|| Failure::new(Code::Unsupported))?
        .inner()
        .clone();
    let settings = app
        .try_state::<Arc<SettingsStore>>()
        .ok_or_else(|| Failure::new(Code::Unsupported))?
        .inner()
        .clone();
    let handoff = NativeCoreHandoff { core, settings };
    match core_switch::run(&handoff) {
        core_switch::Outcome::Updated => Ok(CoreResult::Updated),
        core_switch::Outcome::Unchanged(_) => Ok(CoreResult::Unchanged),
        core_switch::Outcome::Failed => Err(Failure::new(Code::Unsupported)),
    }
}

/// The existing native APIs behind `core_switch::Handoff`. It only reads until
/// the read-only eligibility gate has passed; then it submits the one C8 stop,
/// waits for that accepted stop's guard to clear, performs the bounded native
/// preparation and starts exactly the prepared target. The sampled launch
/// target travels in every explicit target so no later settings read can
/// silently redirect the switch.
struct NativeCoreHandoff {
    core: Arc<CoreManager>,
    settings: Arc<SettingsStore>,
}

impl NativeCoreHandoff {
    fn runtime(&self) -> Result<&crate::manager::Runtime, core_switch::StepError> {
        self.core.runtime().ok_or(core_switch::StepError)
    }

    fn status(&self) -> Result<ManagerStatus, core_switch::StepError> {
        self.core.status().map_err(|_| core_switch::StepError)
    }
}

impl core_switch::Handoff for NativeCoreHandoff {
    fn sample(&self) -> Result<core_switch::Observed, core_switch::StepError> {
        use core_switch::{Instance, Observed, Running, Source, Viability};

        let deadline = Instant::now() + Duration::from_secs(3);
        let snapshot = tauri::async_runtime::block_on(
            self.core.proof_snapshot(self.settings.clone(), deadline),
        );
        if !snapshot.connected {
            // A busy proof admission, a slow observation or a publication
            // superseded by the diagnostic heartbeat saw no complete evidence.
            // Re-read at the bounded pace; everything else is unverified and
            // preserved.
            return Ok(match snapshot.code {
                Some(Code::TransactionBusy | Code::Timeout) | None => Observed::Busy,
                _ => Observed::Unverified,
            });
        }
        let verified = snapshot.native_seam.compatibility.is_some();
        let Some(status) = snapshot.status else {
            return Ok(Observed::Unverified);
        };
        if !verified {
            return Ok(if status.core.state == "absent" {
                Observed::Stopped
            } else {
                Observed::Unverified
            });
        }
        let Some(identity) = status.core.identity.clone() else {
            return Ok(Observed::Unverified);
        };
        let Some(core_build) = status.core.build.clone() else {
            return Ok(Observed::Unverified);
        };
        let Some(target) = status.launch_target.clone() else {
            return Ok(Observed::Unverified);
        };
        let launch = match launch(&target) {
            Some(launch) => launch,
            None => return Ok(Observed::Unsupported),
        };
        let source = launch.source;
        let instance = Instance {
            pid: identity.pid,
            started_at: u64::try_from(identity.started_at).map_err(|_| core_switch::StepError)?,
        };
        let busy = status.active_transaction()
            || status
                .recent_commands
                .iter()
                .any(|receipt| !receipt.terminal());
        if source != Source::Bundled {
            return Ok(Observed::Running(Running {
                revision: status.revision.as_u64(),
                instance,
                launch,
                already_target: false,
                busy,
                active: false,
                idle_ms: 0,
                viability: Viability::Unknown,
            }));
        }
        let app_build = match self.core.runtime() {
            Some(runtime) => match runtime.current_app_build() {
                Ok(build) => build,
                Err(_) => return Ok(Observed::Unsupported),
            },
            None => return Ok(Observed::Unsupported),
        };
        // `proof_snapshot` already verified this exact Core. The second native
        // read only supplies the core-owned idle counters it does not retain;
        // identity and the full build must still match before any stop. A read
        // failure preserves the Core because the idle facts are unproven.
        let idle_deadline = Instant::now() + Duration::from_secs(3);
        let captured = match crate::services::capture_contract_target(
            &self.settings,
            &status,
            idle_deadline,
        ) {
            Ok(captured) => captured,
            Err(_) => return Ok(Observed::Unverified),
        };
        let lifecycle = match tauri::async_runtime::block_on(crate::control::lifecycle_get(
            &captured,
            idle_deadline,
        )) {
            Ok(lifecycle) => lifecycle,
            Err(_) => return Ok(Observed::Unverified),
        };
        if lifecycle.identity != identity || lifecycle.build != core_build {
            return Ok(Observed::Unverified);
        }
        let (active, idle_ms) = lifecycle.idle_facts();
        // Native preparation reuses an exact candidate before its stale-manager
        // check, but a stale manager must never be asked to stage this App.
        // Only these two existing manager proofs make the post-stop path viable.
        let prepared = status.candidate.as_ref().filter(|candidate| {
            candidate.build == app_build
                && matches!(candidate.state.as_str(), "prepared" | "verified")
        });
        let viability = match prepared {
            Some(candidate) => Viability::Prepared {
                candidate_id: candidate.candidate_id.clone(),
            },
            None if status.manager_build == app_build => Viability::Manager,
            None => Viability::Stale,
        };
        Ok(Observed::Running(Running {
            revision: status.revision.as_u64(),
            instance,
            launch,
            already_target: core_build == app_build,
            busy,
            active,
            idle_ms,
            viability,
        }))
    }

    fn stop(
        &self,
        target: core_switch::Target,
    ) -> Result<core_switch::StopReceipt, core_switch::StopError> {
        // One read-only confirmation immediately before the only mutation. A
        // changed revision, instance, launch target, running state or open
        // transaction/receipt preserves the Core before any stop is submitted.
        let status = self
            .core
            .status()
            .map_err(|_| core_switch::StopError::Failed)?;
        if !still_target(&status, &target) {
            return Err(core_switch::StopError::Changed);
        }
        let identity = status
            .core
            .identity
            .clone()
            .ok_or(core_switch::StopError::Changed)?;
        let operation = self
            .core
            .submit_stop_observed(&status, identity)
            .map_err(|_| core_switch::StopError::Failed)?;
        // Exactly this accepted operation is queried. A timeout or another
        // terminal receipt is a failure: no new stop and no other command.
        let outcome = self
            .core
            .wait_stop_receipt_within(&operation, crate::core::STOP_RECEIPT_BUDGET)
            .map_err(|_| core_switch::StopError::Failed)?;
        Ok(core_switch::StopReceipt {
            operation: operation.as_str().to_owned(),
            revision: outcome.status.revision.as_u64(),
        })
    }

    fn settle(
        &self,
        receipt: &core_switch::StopReceipt,
    ) -> Result<core_switch::Settlement, core_switch::StopError> {
        let status = self
            .core
            .status()
            .map_err(|_| core_switch::StopError::Failed)?;
        let operation =
            OperationId::parse(&receipt.operation).map_err(|_| core_switch::StopError::Failed)?;
        Ok(core_switch::Settlement {
            revision: settled_stop(&status, &operation, receipt.revision),
            target: status.launch_target.as_ref().and_then(launch),
        })
    }

    fn prepare(&self, revision: u64) -> Result<core_switch::Candidate, core_switch::PrepareError> {
        let runtime = self
            .runtime()
            .map_err(|_| core_switch::PrepareError::Failed)?;
        let prepared = runtime
            .prepare_candidate(Some(&Revision::from_u64(revision)))
            .map_err(prepare_error)?;
        let candidate = prepared
            .status
            .candidate
            .as_ref()
            .filter(|candidate| candidate.candidate_id == prepared.candidate_id)
            .ok_or(core_switch::PrepareError::Failed)?;
        Ok(core_switch::Candidate {
            id: prepared.candidate_id,
            revision: prepared.status.revision.as_u64(),
            build: candidate.build.build_id.clone(),
            state: candidate.state.clone(),
        })
    }

    fn staged(&self) -> Result<core_switch::Staged, core_switch::StepError> {
        let status = self.status()?;
        Ok(staged(&status))
    }

    fn configure(
        &self,
        revision: u64,
        target: core_switch::Launch,
    ) -> Result<core_switch::Staged, core_switch::StepError> {
        let runtime = self.runtime()?;
        let configured = runtime
            .configure_target_confirmed(Revision::from_u64(revision), launch_target(&target))
            .map_err(|_| core_switch::StepError)?;
        Ok(staged(&configured))
    }

    fn start(
        &self,
        revision: u64,
        candidate: &core_switch::Candidate,
    ) -> Result<core_switch::Started, core_switch::StepError> {
        let runtime = self.runtime()?;
        let status = runtime
            .start_confirmed(Revision::from_u64(revision), candidate.id.clone())
            .map_err(|_| core_switch::StepError)?;
        Ok(started(&status))
    }

    fn pause(&self) {
        std::thread::sleep(core_switch::RECHECK_PACE);
    }
}

fn launch(target: &LaunchTarget) -> Option<core_switch::Launch> {
    use core_switch::Source;

    let source = match target.source.as_str() {
        "bundled" => Source::Bundled,
        "custom" => Source::Custom,
        _ => Source::Other,
    };
    let config = PathBuf::from(&target.config_path);
    let state = PathBuf::from(&target.state_dir);
    if !config.is_absolute() || !state.is_absolute() {
        return None;
    }
    Some(core_switch::Launch {
        config,
        state,
        source,
        candidate_id: target.candidate_id.clone(),
    })
}

fn launch_target(target: &core_switch::Launch) -> LaunchTarget {
    LaunchTarget {
        config_path: target.config.to_string_lossy().into_owned(),
        state_dir: target.state.to_string_lossy().into_owned(),
        source: target.source.as_str().into(),
        candidate_id: target.candidate_id.clone(),
    }
}

fn staged(status: &ManagerStatus) -> core_switch::Staged {
    core_switch::Staged {
        revision: status.revision.as_u64(),
        target: status.launch_target.as_ref().and_then(launch),
        candidate: candidate_facts(status),
        blocked: status.active_transaction()
            || status
                .recent_commands
                .iter()
                .any(|receipt| !receipt.terminal()),
        core: core_facts(status),
    }
}

fn started(status: &ManagerStatus) -> core_switch::Started {
    core_switch::Started {
        revision: status.revision.as_u64(),
        target: status.launch_target.as_ref().and_then(launch),
        candidate: candidate_facts(status),
        core: core_facts(status),
    }
}

fn candidate_facts(status: &ManagerStatus) -> Option<core_switch::CandidateFacts> {
    status
        .candidate
        .as_ref()
        .map(|candidate| core_switch::CandidateFacts {
            id: candidate.candidate_id.clone(),
            build: candidate.build.build_id.clone(),
            state: candidate.state.clone(),
        })
}

/// A stopped configured target has no identity. Any running or unverified
/// identity keeps the status occupied so configure/start cannot proceed.
fn core_facts(status: &ManagerStatus) -> Option<core_switch::CoreFacts> {
    status
        .core
        .identity
        .as_ref()
        .map(|_| core_switch::CoreFacts {
            build: status
                .core
                .build
                .as_ref()
                .map(|build| build.build_id.clone())
                .unwrap_or_default(),
        })
}

/// The exact accepted stop receipt must still prove the stop while its manual
/// guard, transaction and identity have cleared. `Some` is the settled status
/// revision; `None` means the same guard is still present.
fn settled_stop(status: &ManagerStatus, operation: &OperationId, revision: u64) -> Option<u64> {
    if status.revision.as_u64() < revision
        || status.manual_stop.is_some()
        || status.active_transaction()
        || status
            .recent_commands
            .iter()
            .any(|receipt| !receipt.terminal())
        || core_facts(status).is_some()
        || !CoreManager::confirmed_stop(status, operation)
    {
        return None;
    }
    Some(status.revision.as_u64())
}

/// A definite pre-acceptance `transaction_busy` refusal: either no command
/// object exists (the transport call never returned a reply), or the manager
/// itself rejected the exact request before acceptance (its frozen error reply
/// carries `transaction_busy` with no result). Anything else, including any
/// uncertain acknowledgement that kept the submitted request ID without a
/// manager refusal, is terminal and must never be retried.
fn prepare_error(error: crate::manager::ManagerError) -> core_switch::PrepareError {
    let refused_by_manager = error.frozen_reply.as_ref().is_some_and(|reply| {
        reply.result.is_none()
            && reply
                .error
                .as_ref()
                .is_some_and(|reply| reply.code == crate::manager::CODE_TRANSACTION_BUSY)
    });
    let definite = error.current_status.is_none()
        && (refused_by_manager || (error.request_id.is_none() && error.frozen_reply.is_none()));
    if error.code == Code::TransactionBusy && definite {
        core_switch::PrepareError::Busy
    } else {
        core_switch::PrepareError::Failed
    }
}

/// Read-only pre-stop confirmation. Extracted so the zero-stop gate can be
/// exercised without a manager socket: no mutation is submitted unless this is
/// true for the exact sampled revision, instance and launch target.
fn still_target(status: &ManagerStatus, target: &core_switch::Target) -> bool {
    status.revision.as_u64() == target.revision
        && status.core.running()
        && status.identity_matches(target.instance.pid, target.instance.started_at)
        && target.launch.source == core_switch::Source::Bundled
        && status.launch_target.as_ref().is_some_and(|launch_target| {
            Path::new(&launch_target.config_path) == target.launch.config.as_path()
                && Path::new(&launch_target.state_dir) == target.launch.state.as_path()
                && launch_target.source == "bundled"
                && launch_target.candidate_id == target.launch.candidate_id
        })
        && !status.active_transaction()
        && status
            .recent_commands
            .iter()
            .all(|receipt| receipt.terminal())
}

struct NativeDownload {
    downloaded: github::DownloadedUpdate,
    staging: tempfile::TempDir,
}

fn pinned_key_is_usable() -> bool {
    let encoded = trusted_key::updater_public_key();
    if encoded.trim().is_empty() {
        return false;
    }
    signature::TrustedKey::from_base64(encoded).is_ok()
}

fn release_is_current(error: &UpdateError) -> bool {
    error.code() == Code::SourceInvalid
        && error.detail() == "release is not newer than the installed version"
}

fn installed_version() -> Result<Version, Failure> {
    let executable = std::env::current_exe()
        .ok()
        .and_then(|path| fs::canonicalize(path).ok())
        .ok_or_else(|| Failure::new(Code::Unsupported))?;
    let bundle = install::bundle_of_executable(&executable)
        .ok_or_else(|| Failure::new(Code::Unsupported))?;
    let installed =
        bundle::inspect_installed_app(bundle).map_err(|error| Failure::new(error.code()))?;
    stable_version(installed.version()).ok_or_else(|| Failure::new(Code::Unsupported))
}

fn stable_version(value: &str) -> Option<Version> {
    let digits = value.strip_prefix("0.1.")?;
    if digits.is_empty()
        || digits.len() > 20
        || (digits.len() > 1 && digits.starts_with('0'))
        || !digits.bytes().all(|byte| byte.is_ascii_digit())
    {
        return None;
    }
    digits.parse::<u64>().ok().map(Version::stable)
}

fn valid_offer_id(value: &str) -> bool {
    (16..=128).contains(&value.len()) && value.bytes().all(|byte| byte.is_ascii_hexdigit())
}

fn valid_installed_bundle(path: &Path) -> bool {
    path.is_absolute()
        && path.file_name() == Some(OsStr::new(install::APP_BUNDLE_NAME))
        && path.components().all(|component| {
            matches!(
                component,
                std::path::Component::RootDir | std::path::Component::Normal(_)
            )
        })
}

fn random_hex() -> Result<String, Failure> {
    let mut bytes = [0_u8; 16];
    let status = unsafe { libc::getentropy(bytes.as_mut_ptr().cast(), bytes.len()) };
    if status != 0 {
        return Err(Failure::new(Code::Io));
    }
    Ok(bytes.iter().map(|byte| format!("{byte:02x}")).collect())
}

fn refusal_failure(error: ReplaceRefusal) -> Failure {
    let recovery = matches!(
        error,
        ReplaceRefusal::RecoveryRequired
            | ReplaceRefusal::Intent(intent::IntentError::RecoveryRequired)
    );
    if recovery {
        Failure::recovery(error.code())
    } else {
        Failure::new(error.code())
    }
}

fn native(app: &AppHandle) -> Result<Arc<Updater<NativeSession>>, Code> {
    app.try_state::<Arc<Updater<NativeSession>>>()
        .map(|state| state.inner().clone())
        .ok_or(Code::Unsupported)
}

/// Check the fixed stable release once. Native performs all network and
/// credential work; the renderer receives only the allowlisted status DTO.
#[tauri::command]
pub async fn updater_check(app: AppHandle) -> Result<Status, Code> {
    let updater = native(&app)?;
    tauri::async_runtime::spawn_blocking(move || updater.check())
        .await
        .map_err(|_| Code::Io)?
}

/// Return the last native observation without starting a network check.
#[tauri::command]
pub fn updater_status(app: AppHandle) -> Result<Status, Code> {
    native(&app)?.status()
}

/// Ask the native secure prompt to store the fixed release credential. No
/// value is accepted from the WebView.
#[tauri::command]
pub async fn updater_authorize(app: AppHandle) -> Result<Status, Code> {
    let updater = native(&app)?;
    tauri::async_runtime::spawn_blocking(move || {
        updater.authorize(|| {
            tauri::async_runtime::block_on(authorization::prompt_and_store(&app))
                .map_err(|error| Failure::new(error.code()))
        })
    })
    .await
    .map_err(|_| Code::Io)?
}

/// Install the one offer this process issued. Stale IDs are ignored, and a
/// successful durable replacement reopens the exact installed path before the
/// existing GUI exit path runs. The Core is untouched here.
#[tauri::command]
pub async fn updater_install(app: AppHandle, offer_id: String) -> Result<Status, Code> {
    let updater = native(&app)?;
    tauri::async_runtime::spawn_blocking(move || {
        let status = updater.install(&offer_id)?;
        if status.state == State::RestartPending {
            crate::core::request_exit(&app);
        }
        Ok(status)
    })
    .await
    .map_err(|_| Code::Io)?
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::collections::VecDeque;
    use std::sync::{Arc, Mutex as StdMutex};

    #[derive(Default)]
    struct FakeState {
        discovery: Option<Discovery<()>>,
        calls: Vec<&'static str>,
        replace: Option<Failure>,
        restart: Option<Failure>,
        reopen: Option<Failure>,
        reconcile: Option<Reconcile>,
        reconcile_errors: VecDeque<ReplaceRefusal>,
        core: Option<Result<CoreResult, Failure>>,
        reopened: Vec<PathBuf>,
    }

    #[derive(Clone)]
    struct FakeSession {
        state: Arc<StdMutex<FakeState>>,
    }

    impl FakeSession {
        fn new() -> Self {
            Self {
                state: Arc::new(StdMutex::new(FakeState {
                    discovery: Some(Discovery::Current),
                    reconcile: Some(Reconcile::NoIntent),
                    core: Some(Ok(CoreResult::Unchanged)),
                    ..FakeState::default()
                })),
            }
        }

        fn call(&self, name: &'static str) {
            self.state.lock().unwrap().calls.push(name);
        }

        fn set(&self, change: impl FnOnce(&mut FakeState)) {
            change(&mut self.state.lock().unwrap());
        }
    }

    impl Session for FakeSession {
        type Target = ();
        type Download = ();
        type Prepared = ();

        fn installed(&self) -> Result<Version, Failure> {
            Ok(Version::stable(30))
        }

        fn discover(&self, _installed: Version) -> Result<Discovery<()>, Failure> {
            self.call("discover");
            Ok(self
                .state
                .lock()
                .unwrap()
                .discovery
                .clone()
                .unwrap_or(Discovery::Current))
        }

        fn download(&self, _target: &()) -> Result<(), Failure> {
            self.call("download");
            Ok(())
        }

        fn prepare(&self, _download: ()) -> Result<(), Failure> {
            self.call("prepare");
            Ok(())
        }

        fn replace(
            &self,
            _prepared: (),
            _target: &(),
            operation_id: &str,
            _store: &IntentStore,
        ) -> Result<Replacement, Failure> {
            self.call("replace");
            if let Some(failure) = self.state.lock().unwrap().replace {
                return Err(failure);
            }
            Ok(Replacement {
                install_path: PathBuf::from("/Applications/Sluice.app"),
                operation_id: operation_id.to_owned(),
                revision: 7,
            })
        }

        fn record_restart(
            &self,
            _replacement: &Replacement,
            _store: &IntentStore,
        ) -> Result<(), Failure> {
            self.call("record_restart");
            self.state.lock().unwrap().restart.map_or(Ok(()), Err)
        }

        fn reopen(&self, path: &Path) -> Result<(), Failure> {
            self.call("reopen");
            let mut state = self.state.lock().unwrap();
            state.reopened.push(path.to_path_buf());
            state.reopen.map_or(Ok(()), Err)
        }

        fn reconcile(&self, _store: &IntentStore) -> Result<Reconcile, ReplaceRefusal> {
            self.call("reconcile");
            let mut state = self.state.lock().unwrap();
            if let Some(error) = state.reconcile_errors.pop_front() {
                return Err(error);
            }
            Ok(state.reconcile.clone().unwrap_or(Reconcile::NoIntent))
        }

        fn finish_core(&self) -> CoreFuture<'_> {
            self.call("finish_core");
            let result = self
                .state
                .lock()
                .unwrap()
                .core
                .unwrap_or(Ok(CoreResult::Unchanged));
            Box::pin(async move { result })
        }
    }

    fn store() -> (tempfile::TempDir, IntentStore) {
        let root = tempfile::tempdir().unwrap();
        let store = IntentStore::new(root.path().canonicalize().unwrap().join("intent")).unwrap();
        (root, store)
    }

    /// A durable `replaced` record without touching a real App, signature or
    /// Core. Startup reconciliation tests need an intent to inspect.
    fn seeded_store() -> (tempfile::TempDir, IntentStore) {
        let (root, store) = store();
        let base = root.path().canonicalize().unwrap();
        let app = base.join("Sluice.app");
        let old = intent::AppIdentity::new("XD63JV858G", "local.sluice.gui", "0.1.29", "48")
            .unwrap()
            .with_gui_cdhash(intent::GuiCdHash::from_bytes([0x11; 20]).unwrap());
        let target = intent::AppIdentity::new("XD63JV858G", "local.sluice.gui", "0.1.30", "49")
            .unwrap()
            .with_gui_cdhash(intent::GuiCdHash::from_bytes([0x22; 20]).unwrap());
        let confirmed = store
            .confirm(intent::ConfirmRequest::new(
                None,
                "0123456789abcdef",
                &app,
                old,
                target,
            ))
            .unwrap();
        let intent::Confirmed::Created(record) = confirmed else {
            panic!("new intent was not created");
        };
        let staging = base.join("staging");
        let backup = intent::BackupLocator::new(&staging, staging.join("Sluice.app")).unwrap();
        let guard = store
            .begin_replace(record.operation_id(), record.revision(), backup.clone())
            .unwrap();
        guard
            .publish(intent::ReplaceOutcome::Installed(
                intent::SyncedInstall::fixture(app, backup),
            ))
            .unwrap();
        (root, store)
    }

    fn progress(target: ()) -> Discovery<()> {
        assert_eq!(target, ());
        Discovery::Available {
            target,
            version: "0.1.31".to_owned(),
        }
    }

    #[test]
    fn empty_pin_is_disabled_and_touches_no_native_boundary() {
        let session = FakeSession::new();
        let (_root, store) = store();
        let updater = Updater::new(session.clone(), store, false, false);
        assert_eq!(updater.check(), Ok(Status::state(State::Disabled)));
        assert_eq!(
            updater.authorize(|| panic!("disabled updater prompted")),
            Ok(Status::state(State::Disabled))
        );
        assert_eq!(
            updater.install("0000000000000000"),
            Ok(Status::state(State::Disabled))
        );
        assert!(session.state.lock().unwrap().calls.is_empty());
        let json = serde_json::to_value(updater.status().unwrap()).unwrap();
        assert_eq!(json, serde_json::json!({"state": "disabled"}));
    }

    #[test]
    fn missing_credential_reports_authorization_required_without_an_offer() {
        let session = FakeSession::new();
        session.set(|state| state.discovery = Some(Discovery::AuthorizationRequired));
        let (_root, store) = store();
        let updater = Updater::new(session, store, true, false);
        let status = updater.check().unwrap();
        assert_eq!(status.state, State::AuthorizationRequired);
        assert_eq!(status.offer_id, None);
        assert_eq!(status.version, None);
    }

    #[test]
    fn one_offer_is_reused_for_the_same_release_and_replaced_for_another() {
        let session = FakeSession::new();
        session.set(|state| state.discovery = Some(progress(())));
        let (_root, store) = store();
        let updater = Updater::new(session.clone(), store, true, false);
        let first = updater.check().unwrap();
        let second = updater.check().unwrap();
        assert_eq!(first.state, State::Available);
        assert_eq!(first.version.as_deref(), Some("0.1.31"));
        assert_eq!(first.offer_id, second.offer_id);
        assert!(first.offer_id.as_deref().is_some_and(valid_offer_id));

        session.set(|state| {
            state.discovery = Some(Discovery::Available {
                target: (),
                version: "0.1.32".to_owned(),
            })
        });
        let third = updater.check().unwrap();
        assert_ne!(first.offer_id, third.offer_id);
        assert_eq!(third.version.as_deref(), Some("0.1.32"));
    }

    #[test]
    fn unauthorized_offer_id_is_ignored_without_side_effects() {
        let session = FakeSession::new();
        session.set(|state| state.discovery = Some(progress(())));
        let (_root, store) = store();
        let updater = Updater::new(session.clone(), store, true, false);
        let issued = updater.check().unwrap().offer_id.unwrap();
        let wrong = if issued == "0000000000000000" {
            "1111111111111111"
        } else {
            "0000000000000000"
        };
        assert_eq!(updater.install(wrong), Err(Code::InvalidRequest));
        assert_eq!(session.state.lock().unwrap().calls, vec!["discover"]);
        // The real offer is still usable and only then starts the pipeline.
        assert_eq!(
            updater.install(&issued).unwrap().state,
            State::RestartPending
        );
        let calls = &session.state.lock().unwrap().calls;
        assert_eq!(
            &calls[1..],
            &["download", "prepare", "replace", "record_restart", "reopen"]
        );
    }

    #[test]
    fn install_runs_the_fixed_native_order_and_returns_restart_pending() {
        let session = FakeSession::new();
        session.set(|state| state.discovery = Some(progress(())));
        let (_root, store) = store();
        let updater = Updater::new(session.clone(), store, true, false);
        let offer = updater.check().unwrap().offer_id.unwrap();
        let status = updater.install(&offer).unwrap();
        assert_eq!(status.state, State::RestartPending);
        assert_eq!(status.version.as_deref(), Some("0.1.31"));
        assert_eq!(status.offer_id, None);
        {
            let state = session.state.lock().unwrap();
            assert_eq!(
                &state.calls[1..],
                &["download", "prepare", "replace", "record_restart", "reopen"]
            );
            assert_eq!(
                state.reopened,
                vec![PathBuf::from("/Applications/Sluice.app")]
            );
        }
        assert_eq!(updater.install(&offer), Err(Code::InvalidRequest));
        assert_eq!(updater.check(), Ok(status));
    }

    #[test]
    fn failed_restart_record_never_reopens_the_bundle() {
        let session = FakeSession::new();
        session.set(|state| {
            state.discovery = Some(progress(()));
            state.restart = Some(Failure::new(Code::Io));
        });
        let (_root, store) = store();
        let updater = Updater::new(session.clone(), store, true, false);
        let offer = updater.check().unwrap().offer_id.unwrap();
        assert_eq!(updater.install(&offer), Err(Code::Io));
        assert!(session.state.lock().unwrap().reopened.is_empty());
        assert_eq!(updater.check().unwrap().state, State::RecoveryRequired);
    }

    #[test]
    fn failed_open_does_not_permit_exit_or_a_new_offer() {
        let session = FakeSession::new();
        session.set(|state| {
            state.discovery = Some(progress(()));
            state.reopen = Some(Failure::new(Code::OpenUnavailable));
        });
        let (_root, store) = store();
        let updater = Updater::new(session, store, true, false);
        let offer = updater.check().unwrap().offer_id.unwrap();
        assert_eq!(updater.install(&offer), Err(Code::OpenUnavailable));
        assert_eq!(updater.check().unwrap().state, State::RecoveryRequired);
    }

    #[test]
    fn install_failure_surfaces_error_and_drops_the_slot() {
        let session = FakeSession::new();
        session.set(|state| {
            state.discovery = Some(progress(()));
            state.replace = Some(Failure::new(Code::Io));
        });
        let (_root, store) = store();
        let updater = Updater::new(session, store, true, false);
        let offer = updater.check().unwrap().offer_id.unwrap();
        assert_eq!(updater.install(&offer), Err(Code::Io));
        assert_eq!(updater.status().unwrap().state, State::Error);
        assert_eq!(updater.install(&offer), Err(Code::InvalidRequest));
    }

    #[test]
    fn uncertain_exchange_surfaces_recovery_not_retry() {
        let session = FakeSession::new();
        session.set(|state| {
            state.discovery = Some(progress(()));
            state.replace = Some(Failure::recovery(Code::Io));
        });
        let (_root, store) = store();
        let updater = Updater::new(session, store, true, false);
        let offer = updater.check().unwrap().offer_id.unwrap();
        assert_eq!(updater.install(&offer), Err(Code::Io));
        assert_eq!(updater.status().unwrap().state, State::RecoveryRequired);
        assert_eq!(updater.check().unwrap().state, State::RecoveryRequired);
    }

    #[test]
    fn authorize_then_check_reaches_available() {
        let session = FakeSession::new();
        session.set(|state| state.discovery = Some(Discovery::AuthorizationRequired));
        let (_root, store) = store();
        let updater = Updater::new(session.clone(), store, true, false);
        assert_eq!(updater.check().unwrap().state, State::AuthorizationRequired);
        let status = updater
            .authorize(|| {
                session.call("authorize");
                session.set(|state| state.discovery = Some(progress(())));
                Ok(Outcome::Stored)
            })
            .unwrap();
        assert_eq!(status.state, State::Available);
        assert_eq!(
            session.state.lock().unwrap().calls,
            vec!["discover", "authorize", "discover"]
        );
    }

    #[test]
    fn cancelled_authorization_does_not_run_another_check() {
        let session = FakeSession::new();
        session.set(|state| state.discovery = Some(Discovery::AuthorizationRequired));
        let (_root, store) = store();
        let updater = Updater::new(session.clone(), store, true, false);
        let before = updater.check().unwrap();
        assert_eq!(updater.authorize(|| Ok(Outcome::Cancelled)), Ok(before));
        assert_eq!(session.state.lock().unwrap().calls, vec!["discover"]);
    }

    #[test]
    fn resume_activates_and_switches_core_only_after_reconcile_proof() {
        let session = FakeSession::new();
        session.set(|state| {
            state.reconcile = Some(Reconcile::Activated);
            state.core = Some(Ok(CoreResult::Updated));
        });
        let (_root, store) = seeded_store();
        let updater = Arc::new(Updater::new(session.clone(), store, true, true));
        assert_eq!(updater.check(), Err(Code::TransactionBusy));
        tauri::async_runtime::block_on(updater.resume());
        let status = updater.status().unwrap();
        assert_eq!(status.state, State::Activated);
        assert_eq!(status.core, Some(CoreState::Updated));
        assert_eq!(
            session.state.lock().unwrap().calls,
            vec!["reconcile", "finish_core"]
        );
    }

    #[test]
    fn startup_pending_is_read_only_until_the_first_proof_settles() {
        let session = FakeSession::new();
        session.set(|state| {
            state.reconcile = Some(Reconcile::Activated);
            state.core = Some(Ok(CoreResult::Updated));
        });
        let (_root, store) = seeded_store();
        let updater = Arc::new(Updater::new(session.clone(), store, true, true));

        // The renderer may read this before the asynchronous startup proof. It
        // must report the pending shape instead of a terminal `current`, and it
        // must never perform the reconciliation itself.
        let early = updater.status().unwrap();
        assert_eq!(early.state, State::Current);
        assert!(early.startup_pending);
        assert_eq!(
            serde_json::to_value(&early).unwrap(),
            serde_json::json!({"state": "current", "startup_pending": true})
        );
        assert_eq!(updater.check(), Err(Code::TransactionBusy));
        assert!(session.state.lock().unwrap().calls.is_empty());

        tauri::async_runtime::block_on(updater.resume());

        let settled = updater.status().unwrap();
        assert_eq!(settled.state, State::Activated);
        assert_eq!(settled.core, Some(CoreState::Updated));
        assert!(!settled.startup_pending);
        assert_eq!(
            serde_json::to_value(&settled).unwrap(),
            serde_json::json!({
                "state": "activated",
                "version": "0.1.30",
                "core": "updated",
            })
        );
        assert_eq!(
            session.state.lock().unwrap().calls,
            vec!["reconcile", "finish_core"]
        );
    }

    #[test]
    fn a_disabled_updater_never_reports_a_pending_startup_proof() {
        let session = FakeSession::new();
        let (_root, store) = store();
        let updater = Updater::new(session, store, false, false);
        assert!(!updater.status().unwrap().startup_pending);
        assert_eq!(
            serde_json::to_value(updater.status().unwrap()).unwrap(),
            serde_json::json!({"state": "disabled"})
        );
    }

    #[test]
    fn startup_retries_intent_lock_contention_and_activates_core_at_most_once() {
        let session = FakeSession::new();
        session.set(|state| {
            state.reconcile_errors = [ReplaceRefusal::Intent(intent::IntentError::Busy)].into();
            state.reconcile = Some(Reconcile::Activated);
            state.core = Some(Ok(CoreResult::Updated));
        });
        let (_root, store) = seeded_store();
        let updater = Arc::new(Updater::new(session.clone(), store, true, true));
        tauri::async_runtime::block_on(async {
            tokio::join!(updater.resume(), updater.resume());
        });
        let status = updater.status().unwrap();
        assert_eq!(status.state, State::Activated);
        assert_eq!(status.core, Some(CoreState::Updated));
        assert_eq!(
            session.state.lock().unwrap().calls,
            vec!["reconcile", "reconcile", "finish_core"]
        );
    }

    #[test]
    fn startup_contention_is_bounded_and_never_reaches_core() {
        let session = FakeSession::new();
        session.set(|state| {
            state.reconcile_errors = [ReplaceRefusal::Intent(intent::IntentError::Busy); 8].into();
            state.reconcile = Some(Reconcile::Activated);
        });
        let (_root, store) = seeded_store();
        let updater = Arc::new(Updater::new(session.clone(), store, true, true));
        tauri::async_runtime::block_on(async {
            updater.resume().await;
            updater.resume().await;
        });
        assert_eq!(updater.status().unwrap().state, State::RecoveryRequired);
        assert_eq!(session.state.lock().unwrap().calls, vec!["reconcile"; 5]);
    }

    #[test]
    fn startup_does_not_retry_a_real_reconciliation_failure() {
        let session = FakeSession::new();
        session.set(|state| {
            state.reconcile_errors = [ReplaceRefusal::Intent(
                intent::IntentError::RecoveryRequired,
            )]
            .into();
            state.reconcile = Some(Reconcile::Activated);
        });
        let (_root, store) = seeded_store();
        let updater = Arc::new(Updater::new(session.clone(), store, true, true));
        assert!(updater.status().unwrap().startup_pending);
        tauri::async_runtime::block_on(updater.resume());
        let settled = updater.status().unwrap();
        assert_eq!(settled.state, State::RecoveryRequired);
        assert!(!settled.startup_pending);
        assert_eq!(session.state.lock().unwrap().calls, vec!["reconcile"]);
    }

    #[test]
    fn resume_does_not_schedule_core_again_after_a_previous_activation() {
        let session = FakeSession::new();
        session.set(|state| state.reconcile = Some(Reconcile::AlreadyActivated));
        let (_root, store) = seeded_store();
        let updater = Arc::new(Updater::new(session.clone(), store, true, true));
        tauri::async_runtime::block_on(updater.resume());
        let status = updater.status().unwrap();
        assert_eq!(status.state, State::Activated);
        assert_eq!(status.core, None);
        assert_eq!(session.state.lock().unwrap().calls, vec!["reconcile"]);
    }

    #[test]
    fn resume_keeps_restart_pending_when_old_image_still_runs() {
        let session = FakeSession::new();
        session.set(|state| state.reconcile = Some(Reconcile::OldStillRunning));
        let (_root, store) = seeded_store();
        let updater = Arc::new(Updater::new(session.clone(), store, true, true));
        tauri::async_runtime::block_on(updater.resume());
        assert_eq!(updater.status().unwrap().state, State::RestartPending);
        assert_eq!(session.state.lock().unwrap().calls, vec!["reconcile"]);
    }

    #[test]
    fn resume_reports_recovery_without_stopping_core() {
        let session = FakeSession::new();
        session.set(|state| state.reconcile = Some(Reconcile::RecoveryRequired));
        let (_root, store) = seeded_store();
        let updater = Arc::new(Updater::new(session.clone(), store, true, true));
        tauri::async_runtime::block_on(updater.resume());
        assert_eq!(updater.status().unwrap().state, State::RecoveryRequired);
        assert_eq!(session.state.lock().unwrap().calls, vec!["reconcile"]);
    }

    #[test]
    fn resume_reports_waiting_idle_without_turning_activation_into_error() {
        let session = FakeSession::new();
        session.set(|state| {
            state.reconcile = Some(Reconcile::Activated);
            state.core = Some(Ok(CoreResult::WaitingIdle));
        });
        let (_root, store) = seeded_store();
        let updater = Arc::new(Updater::new(session, store, true, true));
        tauri::async_runtime::block_on(updater.resume());
        let status = updater.status().unwrap();
        assert_eq!(status.state, State::Activated);
        assert_eq!(status.core, Some(CoreState::WaitingIdle));
    }

    #[test]
    fn core_failure_is_visible_without_turning_activation_into_error() {
        let session = FakeSession::new();
        session.set(|state| {
            state.reconcile = Some(Reconcile::Activated);
            state.core = Some(Err(Failure::new(Code::Io)));
        });
        let (_root, store) = seeded_store();
        let updater = Arc::new(Updater::new(session, store, true, true));
        tauri::async_runtime::block_on(updater.resume());
        let status = updater.status().unwrap();
        assert_eq!(status.state, State::Activated);
        assert_eq!(status.core, Some(CoreState::Failed));
    }

    #[test]
    fn the_read_only_stop_confirmation_requires_the_exact_sampled_core() {
        let mut status = crate::manager::tests_support::status_fixture("status-manual-stop.json");
        let manual_stop = status.manual_stop.clone();
        assert!(manual_stop.is_some());
        status.manual_stop = None;
        let target = core_switch::Target {
            revision: status.revision.as_u64(),
            instance: core_switch::Instance {
                pid: 123,
                started_at: 1_700_000_000_000,
            },
            launch: core_switch::Launch {
                config: PathBuf::from("/tmp/router-config.toml"),
                state: PathBuf::from("/tmp/router-state"),
                source: core_switch::Source::Bundled,
                candidate_id: "candidate-1".into(),
            },
        };
        assert!(still_target(&status, &target));

        let mut changed = status.clone();
        changed.revision = Revision::from_u64(status.revision.as_u64() - 1);
        assert!(!still_target(&changed, &target));

        let mut changed = status.clone();
        changed.core.identity.as_mut().unwrap().pid = 124;
        assert!(!still_target(&changed, &target));

        let mut changed = status.clone();
        changed.core.state = "unverified".into();
        assert!(!still_target(&changed, &target));

        let mut changed = status.clone();
        changed.launch_target.as_mut().unwrap().config_path = "/tmp/operator-config.toml".into();
        assert!(!still_target(&changed, &target));

        let mut changed = status.clone();
        changed.launch_target.as_mut().unwrap().candidate_id = "candidate-operator".into();
        assert!(!still_target(&changed, &target));

        let mut changed = status.clone();
        changed.manual_stop = manual_stop;
        assert!(!still_target(&changed, &target));

        let mut changed = status;
        changed
            .recent_commands
            .push(crate::manager::CommandReceipt {
                id: crate::manager::OperationId::parse(&"1".repeat(32)).unwrap(),
                request_digest: "a".repeat(64),
                accepted_revision: changed.revision.clone(),
                state: "accepted".into(),
                result_code: String::new(),
            });
        assert!(!still_target(&changed, &target));
    }

    #[test]
    fn the_stop_settlement_uses_that_exact_receipt_after_the_guard_clears() {
        let status = crate::manager::tests_support::status_fixture("status-manual-stop.json");
        let operation = status.manual_stop.as_ref().unwrap().operation_id.clone();
        assert_eq!(
            settled_stop(&status, &operation, status.revision.as_u64()),
            None
        );
        let mut settled = status.clone();
        settled.manual_stop = None;
        // The stopped instance has no identity any more; the manager reports
        // its configured target as unverified/absent rather than running.
        settled.core.state = "unverified".into();
        settled.core.identity = None;
        settled.core.build = None;
        settled
            .recent_commands
            .push(crate::manager::CommandReceipt {
                id: operation.clone(),
                request_digest: "a".repeat(64),
                accepted_revision: settled.revision.clone(),
                state: "completed".into(),
                result_code: crate::core::STOP_RECEIPT.into(),
            });
        let revision = settled.revision.as_u64();
        assert_eq!(settled_stop(&settled, &operation, revision), Some(revision));

        // Another completed operation, a still-present manual intent or a
        // running identity never proves this stop.
        let other = crate::manager::OperationId::parse(&"3".repeat(32)).unwrap();
        assert_eq!(settled_stop(&settled, &other, revision), None);
        let mut still_active = settled.clone();
        still_active.manual_stop = status.manual_stop.clone();
        assert_eq!(settled_stop(&still_active, &operation, revision), None);
        let mut still_running = settled.clone();
        still_running.core = status.core.clone();
        assert_eq!(settled_stop(&still_running, &operation, revision), None);
        assert_eq!(settled_stop(&settled, &operation, revision + 1), None);
    }

    #[test]
    fn only_a_definite_pre_acceptance_busy_prepare_is_retryable() {
        use crate::manager::{code_from_manager, ManagerError, Reply, ReplyError};
        let definite = ManagerError::new(code_from_manager("transaction_busy"));
        assert_eq!(prepare_error(definite), core_switch::PrepareError::Busy);
        // The manager itself refused the exact request before acceptance: its
        // frozen reply has no result and names only `transaction_busy`.
        let refused = ManagerError::from_reply(&Reply::failure(
            crate::manager::OperationId::parse(&"2".repeat(32)).unwrap(),
            ReplyError {
                code: crate::manager::CODE_TRANSACTION_BUSY.into(),
                current_status: None,
            },
        ));
        assert_eq!(prepare_error(refused), core_switch::PrepareError::Busy);
        // An uncertainty that kept the submitted request ID without any manager
        // reply is never retried.
        let uncertain = ManagerError::uncertain(
            Code::TransactionBusy,
            crate::manager::OperationId::parse(&"1".repeat(32)).unwrap(),
        );
        assert_eq!(prepare_error(uncertain), core_switch::PrepareError::Failed);
        // Any typed current status is a real revision race, never a refusal.
        let status = crate::manager::tests_support::status_fixture("status-manual-stop.json");
        let conflicting = ManagerError {
            current_status: Some(Box::new(status.clone())),
            ..ManagerError::new(Code::TransactionBusy)
        };
        assert_eq!(
            prepare_error(conflicting),
            core_switch::PrepareError::Failed
        );
        let refused_with_status = ManagerError::from_reply(&Reply::failure(
            crate::manager::OperationId::parse(&"3".repeat(32)).unwrap(),
            ReplyError {
                code: crate::manager::CODE_TRANSACTION_BUSY.into(),
                current_status: Some(status),
            },
        ));
        assert_eq!(
            prepare_error(refused_with_status),
            core_switch::PrepareError::Failed
        );
    }

    #[test]
    fn status_serializes_only_the_allowlisted_fields() {
        let session = FakeSession::new();
        session.set(|state| state.discovery = Some(progress(())));
        let (_root, store) = store();
        let updater = Updater::new(session, store, true, false);
        let status = updater.check().unwrap();
        let json = serde_json::to_value(status).unwrap();
        assert_eq!(
            json,
            serde_json::json!({
                "state": "available",
                "version": "0.1.31",
                "offer_id": json["offer_id"],
            })
        );
        assert!(json.get("core").is_none());
        let text = json.to_string();
        assert!(!text.contains("token"));
    }

    #[test]
    fn every_state_is_the_exact_allowlisted_wire_value() {
        let states = [
            (State::Disabled, "disabled"),
            (State::AuthorizationRequired, "authorization_required"),
            (State::Current, "current"),
            (State::Available, "available"),
            (State::Installing, "installing"),
            (State::RestartPending, "restart_pending"),
            (State::Activated, "activated"),
            (State::RecoveryRequired, "recovery_required"),
            (State::Error, "error"),
        ];
        for (state, wire) in states {
            assert_eq!(serde_json::to_value(state).unwrap(), wire);
        }
        let core = [
            (CoreState::WaitingIdle, "waiting_idle"),
            (CoreState::Switching, "switching"),
            (CoreState::Updated, "updated"),
            (CoreState::Unchanged, "unchanged"),
            (CoreState::Failed, "failed"),
        ];
        for (state, wire) in core {
            assert_eq!(serde_json::to_value(state).unwrap(), wire);
        }
    }

    #[test]
    fn install_ready_state_keeps_the_offer_id_until_the_pipeline_runs() {
        let session = FakeSession::new();
        session.set(|state| state.discovery = Some(progress(())));
        let (_root, store) = store();
        let updater = Updater::new(session, store, true, false);
        let offer = updater.check().unwrap().offer_id.unwrap();
        let status = updater.status().unwrap();
        assert_eq!(status.state, State::Available);
        assert_eq!(status.offer_id.as_deref(), Some(offer.as_str()));
    }

    #[test]
    fn installed_stable_parser_refuses_non_stable_versions() {
        assert_eq!(stable_version("0.1.30"), Some(Version::stable(30)));
        assert_eq!(stable_version("0.1.030"), None);
        assert_eq!(stable_version("0.1."), None);
        assert_eq!(stable_version("0.2.1"), None);
        assert_eq!(stable_version("0.1.2x"), None);
    }

    #[test]
    fn install_path_must_be_the_exact_canonical_bundle_name() {
        assert!(valid_installed_bundle(Path::new(
            "/Applications/Sluice.app"
        )));
        assert!(!valid_installed_bundle(Path::new(
            "/Applications/Other.app"
        )));
        assert!(!valid_installed_bundle(Path::new("Sluice.app")));
        assert!(!valid_installed_bundle(Path::new(
            "/Applications/Sluice.app/.."
        )));
    }
}
