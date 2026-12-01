//! One bounded native App-replacement transaction for the future client
//! updater.
//!
//! This module exposes no Tauri command, IPC, launcher or WebView entry.
//!
//! The controller composes only reviewed pieces: the typed [`PreparedUpdate`],
//! the measured bundle at the install path, [`install::install_prepared_update`]
//! and the durable [`IntentStore`]. The caller supplies one operation ID and the
//! latest-release revalidation step. It cannot supply an install path, an App
//! identity, a signature decision or a swap: the exact installed bundle is
//! derived from the executing image through `update::install`'s native path
//! rules and measured with `update::bundle`'s installed-App verifier, so a
//! WebView cannot choose where the exchange happens or which identity is
//! replaced.
//!
//! Order, and why:
//!
//! 1. Compatibility checks use only measured disk facts, so an OS that cannot
//!    run the candidate stops before any write. Those facts describe the bundle
//!    at the install path, which may already be the new App while the old one
//!    is still running, so they are never used as proof of what executes.
//! 2. The caller's revalidation must re-read the latest release and refuse a
//!    changed one. A failure stops before any write.
//! 3. [`IntentStore::begin_replace`] writes the `replace_pending` barrier and the
//!    durable operation owner, and holds the advisory lock through the exchange.
//!    That guard, not this process's memory, is what serializes writers: at most
//!    one caller can pass the barrier and reach the exchange, and no other
//!    writer can advance the record while the attempt is open.
//! 4. Exactly one exchange attempt runs. There is no retry, no second operation
//!    and no restart inferred from bytes on disk.
//! 5. Only a successful, synced install receipt lets the guard publish
//!    [`Phase::Replaced`]. An install error, even with [`SwapState::Applied`],
//!    requires recovery; a proven [`SwapState::NotApplied`] keeps the pending
//!    barrier with a durable not-applied owner record.
//!    Nothing here removes a kept staging tree: after an applied, unsynced or
//!    uncertain exchange it may hold the only backup.
//!
//! A later restart request is a separate, explicit step
//! ([`record_restart_requested`]) that only advances an already recorded
//! replacement. It does not launch, terminate or hand off anything.
//!
//! [`reconcile_running`] uses dynamic self-signature proof and the exact
//! kernel executable path, relative to the pins read under the intent lock.

#![cfg(target_os = "macos")]

use super::{
    bundle::{self, BundleError, ExpectedInstalled, Runner, SystemRunner, BUNDLE_IDENTIFIER},
    github::{ReleaseTarget, Version},
    install::{self, InstallError, SwapState},
    intent::{
        execution, AppIdentity, BackupLocator, ConfirmRequest, Confirmed, GuiCdHash, Inspect,
        IntentError, IntentRecord, IntentStore, Phase, ReconcileOutcome, ReplaceGuard,
        ReplaceOutcome, SyncedInstall,
    },
    prepare::PreparedUpdate,
};
use crate::error::Code;
use std::{
    error::Error,
    ffi::OsStr,
    fmt,
    os::unix::ffi::OsStrExt,
    path::{Component, Path, PathBuf},
};

/// What the release metadata of one candidate contributes to the transaction,
/// copied from the verified [`PreparedUpdate`].
///
/// These are metadata facts only. The install path, the old App identity and
/// the exchange decision come from the bundle measurement and the reviewed
/// install entry, not from this value.
pub(crate) struct CandidateFacts {
    target: Version,
    team_id: String,
    version: String,
    build_id: String,
    minimum_system: String,
}

impl CandidateFacts {
    fn from_prepared(prepared: &PreparedUpdate) -> Self {
        let bound = prepared.verified_app().bound();
        Self {
            target: prepared.target().version(),
            team_id: bound.team_id().to_owned(),
            version: bound.version().to_owned(),
            build_id: prepared.core_build_id().to_owned(),
            minimum_system: bound.core().minimum_system().to_owned(),
        }
    }

    /// Fixture form. The verified-token constructor above remains the only one
    /// production code can reach.
    #[cfg(test)]
    pub(crate) fn fixture(
        target: Version,
        team_id: &str,
        version: &str,
        build_id: &str,
        minimum_system: &str,
    ) -> Self {
        Self {
            target,
            team_id: team_id.to_owned(),
            version: version.to_owned(),
            build_id: build_id.to_owned(),
            minimum_system: minimum_system.to_owned(),
        }
    }
}

/// The measured facts of the App bundle an install would replace.
///
/// This is a disk measurement of the exact canonical installed bundle: its
/// signed identity, the release tuple the install entry authenticates against,
/// and the observed OS version. The path it names can already hold the
/// candidate while the old App is still executing, so this type is never proof
/// of a restart and grants nothing.
#[derive(Debug)]
pub(crate) struct ObservedInstall {
    bundle: PathBuf,
    identity: AppIdentity,
    version: String,
    commit: String,
    bundle_build: String,
    core_binary_sha256: String,
    system_version: Option<String>,
}

impl ObservedInstall {
    /// The exact canonical `<applications>/Sluice.app` that would be
    /// replaced, and the only path the intent record may name.
    pub(crate) fn bundle(&self) -> &Path {
        &self.bundle
    }

    /// The measured signed identity of the bundle on disk.
    pub(crate) fn identity(&self) -> &AppIdentity {
        &self.identity
    }

    /// The `kern.osproductversion` observed before the transaction, or `None`
    /// when the OS could not report it. `None` fails closed.
    pub(crate) fn system_version(&self) -> Option<&str> {
        self.system_version.as_deref()
    }

    fn release_patch(&self) -> Option<u64> {
        self.version.strip_prefix("0.1.")?.parse().ok()
    }

    fn expected_installed(&self) -> Result<ExpectedInstalled<'_>, ReplaceRefusal> {
        ExpectedInstalled::new(
            &self.version,
            &self.commit,
            &self.bundle_build,
            &self.core_binary_sha256,
        )
        .map_err(|_| ReplaceRefusal::RunningUnavailable)
    }
}

/// Why the transaction stopped before any exchange attempt.
///
/// Every variant is a fixed, non-sensitive reason with the shared GUI code the
/// future status/UI mapping uses. `Debug` carries no paths, keys or release
/// bytes.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub(crate) enum ReplaceRefusal {
    /// The caller supplied an unusable operation ID, or a measured identity
    /// could not be expressed as a durable App identity.
    InvalidRequest,
    /// The executing image is not the App at a supported install location, or
    /// the account home could not be established.
    RunningUnavailable,
    /// The bundle named by the executing image did not authenticate as the
    /// pinned signed App.
    RunningUnverified(BundleError),
    /// One of the exact GUI pins could not be established before exchange.
    GuiPinUnavailable,
    /// The selected release is not a strict upgrade of the running App.
    NotAnUpgrade,
    /// The running OS version could not be read or compared.
    CompatibilityUnknown,
    /// The running OS cannot satisfy the candidate's minimum system version.
    Incompatible,
    /// The latest-release revalidation failed with this shared code.
    ReleaseNotCurrent(Code),
    /// A confirmed, pending or recovery intent is already active. This slice
    /// never runs a second operation over it.
    OperationActive,
    /// A restart request named a different operation or revision, or the
    /// intent is not a recorded replacement.
    OperationConflict,
    /// The durable record is damaged or its outcome is uncertain; surface
    /// recovery instead of writing over it.
    RecoveryRequired,
    /// The intent store itself refused the read or write.
    Intent(IntentError),
}

impl ReplaceRefusal {
    pub(crate) fn code(self) -> Code {
        match self {
            Self::InvalidRequest => Code::InvalidRequest,
            Self::RunningUnavailable => Code::Unsupported,
            Self::RunningUnverified(error) => error.code(),
            Self::GuiPinUnavailable => Code::SignatureInvalid,
            Self::NotAnUpgrade => Code::SourceInvalid,
            Self::CompatibilityUnknown => Code::Unsupported,
            Self::Incompatible => Code::RuntimeUnsupported,
            Self::ReleaseNotCurrent(code) => code,
            Self::OperationActive | Self::RecoveryRequired => Code::TransactionBusy,
            Self::OperationConflict => Code::RevisionConflict,
            Self::Intent(error) => intent_code(error),
        }
    }
}

fn intent_code(error: IntentError) -> Code {
    match error {
        IntentError::InvalidRequest => Code::InvalidRequest,
        IntentError::Busy | IntentError::RecoveryRequired => Code::TransactionBusy,
        IntentError::Conflict => Code::RevisionConflict,
        IntentError::Unsupported => Code::Unsupported,
        IntentError::Io => Code::Io,
    }
}

impl fmt::Display for ReplaceRefusal {
    fn fmt(&self, formatter: &mut fmt::Formatter<'_>) -> fmt::Result {
        match self {
            Self::InvalidRequest => {
                write!(formatter, "{}: replacement request is invalid", self.code())
            }
            Self::RunningUnavailable => {
                write!(
                    formatter,
                    "{}: running app is not a supported install",
                    self.code()
                )
            }
            Self::RunningUnverified(error) => error.fmt(formatter),
            Self::GuiPinUnavailable => {
                write!(
                    formatter,
                    "{}: exact GUI code signature unavailable",
                    self.code()
                )
            }
            Self::NotAnUpgrade => {
                write!(
                    formatter,
                    "{}: release is not a strict upgrade",
                    self.code()
                )
            }
            Self::CompatibilityUnknown => {
                write!(
                    formatter,
                    "{}: running system version is unknown",
                    self.code()
                )
            }
            Self::Incompatible => {
                write!(
                    formatter,
                    "{}: running system cannot run the release",
                    self.code()
                )
            }
            Self::ReleaseNotCurrent(code) => {
                write!(formatter, "{code}: latest release is no longer current")
            }
            Self::OperationActive => {
                write!(
                    formatter,
                    "{}: another client update is active",
                    self.code()
                )
            }
            Self::OperationConflict => {
                write!(formatter, "{}: client update intent changed", self.code())
            }
            Self::RecoveryRequired => {
                write!(
                    formatter,
                    "{}: client update intent requires recovery",
                    self.code()
                )
            }
            Self::Intent(error) => error.fmt(formatter),
        }
    }
}

impl Error for ReplaceRefusal {
    fn source(&self) -> Option<&(dyn Error + 'static)> {
        match self {
            Self::RunningUnverified(error) => Some(error),
            Self::Intent(error) => Some(error),
            _ => None,
        }
    }
}

/// What one exchange attempt established, named by the evidence it returned.
#[derive(Debug)]
pub(crate) enum ReplaceResult {
    /// The exchange applied, both parent directories synced, and the typed
    /// receipt was returned. The kept staging tree holds the old-App backup.
    Replaced,
    /// The two names exchanged, but the parent sync that would make the new
    /// names durable did not complete. A crash can still roll the exchange
    /// back, so this is recovery evidence, not a replacement: nothing may
    /// request a restart from it, and the kept staging tree still holds the
    /// only backup.
    Unsynced { failure: InstallError },
    /// Disk facts prove the exchange did not happen. The old App still runs.
    NotApplied { failure: InstallError },
    /// The install returned no receipt and the exchange did or may have moved
    /// the names. The kept staging tree may hold the only backup of the old App.
    Uncertain { failure: InstallError },
}

/// Result of one transaction. `intent` is always the last durable record.
#[derive(Debug)]
pub(crate) struct ReplaceReport {
    result: ReplaceResult,
    intent: IntentRecord,
    outcome_recorded: bool,
    backup: BackupLocator,
}

impl ReplaceReport {
    pub(crate) fn result(&self) -> &ReplaceResult {
        &self.result
    }

    /// The last persisted intent. After a successful barrier this is at least
    /// `replace_pending`; after a recorded replacement it is `replaced` or
    /// `recovery_required`.
    pub(crate) fn intent(&self) -> &IntentRecord {
        &self.intent
    }

    /// Whether `intent` was advanced to the phase this exchange established.
    /// It is false when the outcome write failed and when a proven
    /// `NotApplied` leaves the `replace_pending` barrier in place, because no
    /// phase expresses that state.
    pub(crate) fn outcome_recorded(&self) -> bool {
        self.outcome_recorded
    }

    /// The backup location reserved durably before the exchange. It is always
    /// present once the barrier exists, including for an uncertain or
    /// not-applied outcome: if the exchange applied, the old App is exactly
    /// here, and a caller must never delete it.
    pub(crate) fn backup(&self) -> &BackupLocator {
        &self.backup
    }

    /// The kept private staging directory, named only when the exchange applied
    /// or the outcome is open. It must never be removed after an applied,
    /// unsynced or uncertain exchange.
    pub(crate) fn retained_staging(&self) -> Option<&Path> {
        match &self.result {
            ReplaceResult::Replaced => Some(self.backup.staging()),
            ReplaceResult::Unsynced { failure } | ReplaceResult::Uncertain { failure } => {
                failure.staging_path()
            }
            ReplaceResult::NotApplied { .. } => None,
        }
    }

    /// Whether a successful synced install was durably recorded as replaced.
    pub(crate) fn replacement_durable(&self) -> bool {
        self.intent.phase() == Phase::Replaced
    }
}

/// Replace the App this process runs from with one prepared candidate.
///
/// This is the only production composition of the durable intent, the measured
/// installed bundle, the fail-closed preconditions and the install entry. The
/// install path is derived from the executing image; no caller-supplied path or
/// identity can redirect it.
///
/// `revalidate` must re-read the latest release and the complete release tuple
/// (production: `GitHub::revalidate`) and return its shared code on any
/// mismatch. It runs exactly once, before the durable barrier and the exchange.
///
/// `Err` means no exchange was attempted. Precondition refusals leave the store
/// untouched; a barrier refusal after the record was confirmed leaves an active
/// intent that a later call refuses until a reviewed resolution exists, and
/// this slice provides none.
pub(crate) fn replace_running_app(
    prepared: PreparedUpdate,
    operation_id: &str,
    store: &IntentStore,
    revalidate: impl FnOnce(&ReleaseTarget) -> Result<(), Code>,
) -> Result<ReplaceReport, ReplaceRefusal> {
    let observed = measure_install()?;
    let facts = CandidateFacts::from_prepared(&prepared);
    // The backup location is a property of the prepared staging tree, known
    // before any syscall: the exchange swaps the staged App and the installed
    // App, so after either rename outcome the old App is exactly here.
    let backup = backup_locator(&prepared)?;
    // The release tuple the loaded candidate was signed for; the revalidation
    // closure only compares, it cannot substitute another target.
    let target = prepared.target().clone();
    transaction(
        prepared,
        &facts,
        &observed,
        operation_id,
        store,
        backup,
        |prepared, observed| {
            let old = execution::static_gui_cdhash(observed.bundle())
                .filter(|pin| execution::running_matches(observed.bundle(), *pin))
                .ok_or(ReplaceRefusal::GuiPinUnavailable)?;
            let target = execution::static_gui_cdhash(prepared.staged().bundle_path())
                .filter(|target| *target != old)
                .ok_or(ReplaceRefusal::GuiPinUnavailable)?;
            // The installer checks this again before the exchange. Do not bind
            // a pin read from a staged tree that no longer matches the archive.
            prepared
                .staged()
                .verify_tree()
                .map_err(|_| ReplaceRefusal::GuiPinUnavailable)?;
            Ok((old, target))
        },
        || revalidate(&target),
        |prepared, expected| {
            install::install_prepared_update(prepared, expected).map(SyncedInstall::from_installed)
        },
    )
}

/// The validated backup locator of a prepared candidate.
fn backup_locator(prepared: &PreparedUpdate) -> Result<BackupLocator, ReplaceRefusal> {
    let staging = prepared.staged().staging_path().to_path_buf();
    let staged = prepared.staged().bundle_path().to_path_buf();
    BackupLocator::new(staging, staged).map_err(|_| ReplaceRefusal::RunningUnavailable)
}

/// Fixture entry for the transaction core.
///
/// Production reaches the same core only through [`replace_running_app`], which
/// supplies the opaque [`PreparedUpdate`], the real install entry and the
/// release tuple the candidate was signed for. Tests pass a throwaway candidate,
/// a validated backup locator and a deterministic exchange so every evidence
/// branch can be exercised without signing, notarizing or replacing a real App.
/// Nothing else is injectable: the path, identity and store come from the native
/// measurement.
#[cfg(test)]
#[allow(clippy::too_many_arguments)]
pub(crate) fn run_transaction<C>(
    candidate: C,
    facts: &CandidateFacts,
    observed: &ObservedInstall,
    operation_id: &str,
    store: &IntentStore,
    backup: BackupLocator,
    revalidate: impl FnOnce() -> Result<(), Code>,
    swap: impl FnOnce(C, &ExpectedInstalled<'_>) -> Result<SyncedInstall, InstallError>,
) -> Result<ReplaceReport, ReplaceRefusal> {
    transaction(
        candidate,
        facts,
        observed,
        operation_id,
        store,
        backup,
        |_, _| {
            Ok((
                GuiCdHash::from_bytes([0x11; 20]).unwrap(),
                GuiCdHash::from_bytes([0x22; 20]).unwrap(),
            ))
        },
        revalidate,
        swap,
    )
}

#[allow(clippy::too_many_arguments)]
fn transaction<C>(
    candidate: C,
    facts: &CandidateFacts,
    observed: &ObservedInstall,
    operation_id: &str,
    store: &IntentStore,
    backup: BackupLocator,
    pin_gui: impl FnOnce(&C, &ObservedInstall) -> Result<(GuiCdHash, GuiCdHash), ReplaceRefusal>,
    revalidate: impl FnOnce() -> Result<(), Code>,
    swap: impl FnOnce(C, &ExpectedInstalled<'_>) -> Result<SyncedInstall, InstallError>,
) -> Result<ReplaceReport, ReplaceRefusal> {
    // Observed compatibility first: the signed candidate names the minimum
    // system it requires, and an OS that cannot report or satisfy it must not
    // reach the barrier.
    match observed.system_version() {
        Some(version) if system_supported(&facts.minimum_system, version) => {}
        Some(_) => return Err(ReplaceRefusal::Incompatible),
        None => return Err(ReplaceRefusal::CompatibilityUnknown),
    }
    let installed_patch = observed
        .release_patch()
        .ok_or(ReplaceRefusal::NotAnUpgrade)?;
    if facts.target <= Version::stable(installed_patch) {
        return Err(ReplaceRefusal::NotAnUpgrade);
    }
    let (old_pin, target_pin) = pin_gui(&candidate, observed)?;

    // The latest-release precondition runs before any write. A changed pointer
    // or tuple stops the transaction with the code the caller returned.
    revalidate().map_err(ReplaceRefusal::ReleaseNotCurrent)?;

    let expected = observed.expected_installed()?;
    let target = AppIdentity::new(
        &facts.team_id,
        BUNDLE_IDENTIFIER,
        &facts.version,
        &facts.build_id,
    )
    .map_err(|_| ReplaceRefusal::InvalidRequest)?
    .with_gui_cdhash(target_pin);

    let revision = confirmable_revision(store)?;
    let confirmed = store
        .confirm(ConfirmRequest::new(
            revision,
            operation_id,
            observed.bundle.clone(),
            observed.identity.clone().with_gui_cdhash(old_pin),
            target,
        ))
        .map_err(ReplaceRefusal::Intent)?;
    // An exact repeat would continue a different attempt of the same target.
    // This slice never runs a second operation, so it refuses instead.
    let Confirmed::Created(record) = confirmed else {
        return Err(ReplaceRefusal::OperationActive);
    };
    // The guard writes the `replace_pending` barrier and the durable owner
    // record and holds the advisory lock through the exchange: no second writer
    // can pass this point, and no public call can publish the outcome.
    let guard = store
        .begin_replace(record.operation_id(), record.revision(), backup)
        .map_err(ReplaceRefusal::Intent)?;

    // From here on the durable barrier exists. One attempt, no retry.
    Ok(finish(guard, swap(candidate, &expected)))
}

/// Whether the exchange completed but its parent-directory sync failed, which
/// means the new names are not yet durable.
fn unsynced(failure: &InstallError) -> bool {
    matches!(
        failure,
        InstallError::Exchange { failure, .. }
            if failure.kind == install::SwapFailureKind::SyncFailed
    )
}

/// Measure the App bundle that an install launched from this image would
/// replace. A translocated DMG run, a bare helper, a `sudo` process or a
/// different installed copy is refused before anything is read or written.
///
/// The result is a disk observation only. The path can already hold the
/// candidate while the old App is still executing, so this proves nothing about
/// which image runs and never authorizes a restart.
fn measure_install() -> Result<ObservedInstall, ReplaceRefusal> {
    let home = account_home().ok_or(ReplaceRefusal::RunningUnavailable)?;
    let executable = execution::kernel_executable().ok_or(ReplaceRefusal::RunningUnavailable)?;
    let bundle =
        install::bundle_of_executable(&executable).ok_or(ReplaceRefusal::RunningUnavailable)?;
    measure_install_in(bundle, &home, system_product_version(), &SystemRunner)
}

/// Fixture form of the measurement: the caller supplies the bundle path, the
/// home the install-location policy is evaluated against, the OS product
/// version and the runner. The identity still comes only from the
/// installed-App verifier.
#[cfg(test)]
pub(crate) fn measure_running_install_at(
    bundle: &Path,
    home: &Path,
    system_version: Option<&str>,
    runner: &dyn Runner,
) -> Result<ObservedInstall, ReplaceRefusal> {
    measure_install_in(bundle, home, system_version.map(str::to_owned), runner)
}

fn measure_install_in(
    bundle: &Path,
    home: &Path,
    system_version: Option<String>,
    runner: &dyn Runner,
) -> Result<ObservedInstall, ReplaceRefusal> {
    install::running_install_location(bundle, home).ok_or(ReplaceRefusal::RunningUnavailable)?;
    let bound = bundle::inspect_installed_app_with_runner(bundle, runner)
        .map_err(ReplaceRefusal::RunningUnverified)?;
    // The verified token names the canonical bundle it measured; an App reached
    // through a different spelling is not the one this transaction would move.
    if bound.app_path() != bundle {
        return Err(ReplaceRefusal::RunningUnavailable);
    }
    let identity = AppIdentity::new(
        bound.team_id(),
        BUNDLE_IDENTIFIER,
        bound.version(),
        bound.core().build_id(),
    )
    .map_err(|_| ReplaceRefusal::RunningUnavailable)?;
    Ok(ObservedInstall {
        bundle: bundle.to_path_buf(),
        identity,
        version: bound.version().to_owned(),
        commit: bound.commit().to_owned(),
        bundle_build: bound.bundle_build().to_owned(),
        core_binary_sha256: bound.core().binary_sha256().to_owned(),
        system_version,
    })
}

/// The revision a new confirmation must name: none for an empty store, the
/// read revision for a terminal record, and a refusal for anything still
/// active, uncertain or damaged.
fn confirmable_revision(store: &IntentStore) -> Result<Option<u64>, ReplaceRefusal> {
    Ok(match store.inspect().map_err(ReplaceRefusal::Intent)? {
        Inspect::None => None,
        Inspect::Corrupt => return Err(ReplaceRefusal::RecoveryRequired),
        Inspect::Present(record) => match record.phase() {
            Phase::Activated | Phase::Superseded => Some(record.revision()),
            // A barrier with no published outcome is not "another update is
            // running": it is an attempt awaiting resolution, and this slice
            // provides none.
            Phase::RecoveryRequired | Phase::ReplacePending => {
                return Err(ReplaceRefusal::RecoveryRequired)
            }
            Phase::Confirmed | Phase::Replaced | Phase::RestartRequested => {
                return Err(ReplaceRefusal::OperationActive)
            }
        },
    })
}

/// Persist the phase the exchange evidence established through the owner guard.
///
/// Only the guard may publish `replaced` or `recovery_required` for this
/// attempt, and a proven not-applied exchange leaves the barrier with a durable
/// not-applied owner record. A failed write is reported as unrecorded and
/// never retried.
fn finish(guard: ReplaceGuard, install: Result<SyncedInstall, InstallError>) -> ReplaceReport {
    let backup = guard.backup().clone();
    let pending = guard.pending().clone();
    let (result, outcome) = match install {
        Ok(installed) => (
            ReplaceResult::Replaced,
            ReplaceOutcome::Installed(installed),
        ),
        Err(failure) => match failure.state() {
            Some(SwapState::NotApplied) | None => (
                ReplaceResult::NotApplied { failure },
                ReplaceOutcome::NotApplied,
            ),
            Some(SwapState::Applied) if unsynced(&failure) => (
                ReplaceResult::Unsynced { failure },
                ReplaceOutcome::Uncertain,
            ),
            // In particular, a rename syscall can report an error even when
            // its names look exchanged; that branch never syncs the parents.
            Some(SwapState::Applied | SwapState::Uncertain) => (
                ReplaceResult::Uncertain { failure },
                ReplaceOutcome::Uncertain,
            ),
        },
    };
    match guard.publish(outcome) {
        Ok(published) => ReplaceReport {
            result,
            intent: published.record().clone(),
            outcome_recorded: published.phase().is_some(),
            backup,
        },
        Err(_) => ReplaceReport {
            result,
            intent: pending,
            outcome_recorded: false,
            backup,
        },
    }
}

/// Advance an already recorded replacement to `restart_requested`.
///
/// This grants nothing by itself: it proves the named operation applied, and
/// only then may a later native relaunch or handoff step be requested. It
/// persists the request, and a second call, a wrong revision or a wrong
/// operation is refused. An uncertain outcome stays a recovery case.
pub(crate) fn record_restart_requested(
    store: &IntentStore,
    operation_id: &str,
    revision: u64,
) -> Result<IntentRecord, ReplaceRefusal> {
    let current = match store.inspect().map_err(ReplaceRefusal::Intent)? {
        Inspect::Present(record) => *record,
        Inspect::Corrupt => return Err(ReplaceRefusal::RecoveryRequired),
        Inspect::None => return Err(ReplaceRefusal::OperationConflict),
    };
    if current.operation_id() != operation_id || current.revision() != revision {
        return Err(ReplaceRefusal::OperationConflict);
    }
    if !current.has_gui_pins() {
        return Err(ReplaceRefusal::RecoveryRequired);
    }
    match current.phase() {
        Phase::Replaced => store
            .advance(revision, Phase::RestartRequested)
            .map_err(ReplaceRefusal::Intent),
        Phase::RecoveryRequired => Err(ReplaceRefusal::RecoveryRequired),
        _ => Err(ReplaceRefusal::OperationConflict),
    }
}

/// Activate only a published replacement whose durable B pin matches this
/// process at the exact recorded executable path. There is no disk fallback.
pub(crate) fn reconcile_running(store: &IntentStore) -> Result<ReconcileOutcome, ReplaceRefusal> {
    store
        .reconcile_running()
        .map(|report| report.outcome().clone())
        .map_err(ReplaceRefusal::Intent)
}

#[cfg(test)]
pub(crate) fn reconcile_running_fixture(
    store: &IntentStore,
    executable: impl AsRef<Path>,
    hash: Option<[u8; 20]>,
) -> Result<ReconcileOutcome, ReplaceRefusal> {
    store
        .reconcile_fixture(executable.as_ref(), hash.and_then(GuiCdHash::from_bytes))
        .map(|report| report.outcome().clone())
        .map_err(ReplaceRefusal::Intent)
}

/// Whether `running` satisfies the signed `minimum` system version.
///
/// Both values are dotted decimal. A value that does not parse fails closed,
/// and missing trailing components count as zero.
fn system_supported(minimum: &str, running: &str) -> bool {
    match (system_components(minimum), system_components(running)) {
        (Some(minimum), Some(running)) => running >= minimum,
        _ => false,
    }
}

fn system_components(value: &str) -> Option<[u64; 3]> {
    let mut components = [0_u64; 3];
    let mut count = 0;
    for part in value.split('.') {
        if count == components.len()
            || part.is_empty()
            || part.len() > 4
            || !part.bytes().all(|byte| byte.is_ascii_digit())
        {
            return None;
        }
        components[count] = part.parse().ok()?;
        count += 1;
    }
    (count > 0).then_some(components)
}

/// The running macOS product version, read from the kernel rather than from an
/// environment variable or caller input. `None` fails closed.
fn system_product_version() -> Option<String> {
    let mut size = 64_usize;
    let mut buffer = [0_u8; 64];
    let name = c"kern.osproductversion";
    let status = unsafe {
        libc::sysctlbyname(
            name.as_ptr(),
            buffer.as_mut_ptr().cast(),
            &mut size,
            std::ptr::null_mut(),
            0,
        )
    };
    if status != 0 || size == 0 || size > buffer.len() {
        return None;
    }
    let value = buffer[..size].split(|byte| *byte == 0).next()?;
    let value = std::str::from_utf8(value).ok()?;
    (!value.is_empty()).then(|| value.to_owned())
}

/// The current user's account home, the same source the install-location
/// policy uses. The lookup is safe if another thread changes its own
/// credentials.
fn account_home() -> Option<PathBuf> {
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
        valid_home(&home).then_some(home)
    }
}

fn valid_home(home: &Path) -> bool {
    home.is_absolute()
        && home.components().count() >= 2
        && !home
            .components()
            .any(|part| matches!(part, Component::CurDir | Component::ParentDir))
        && !home
            .as_os_str()
            .as_bytes()
            .windows(2)
            .any(|pair| pair == b"//")
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn system_versions_compare_numerically_and_fail_closed() {
        assert!(system_supported("26.0", "26.0"));
        assert!(system_supported("26.0", "26.0.1"));
        assert!(system_supported("26.0", "26.1"));
        assert!(system_supported("26.0", "27"));
        assert!(!system_supported("26.0", "25.9.9"));
        assert!(!system_supported("26.1", "26.0"));
        for invalid in ["", ".", "26.", ".0", "2x.0", "26.0.0.0", "12345.0"] {
            assert!(!system_supported(invalid, "26.0"), "{invalid}");
            assert!(!system_supported("26.0", invalid), "{invalid}");
        }
    }

    #[test]
    fn the_kernel_product_version_is_readable_and_well_formed() {
        // The real kernel source, not an environment variable. A host that
        // cannot answer must fail closed, which the transaction already treats
        // as `CompatibilityUnknown`.
        let Some(version) = system_product_version() else {
            return;
        };
        assert!(
            system_components(&version).is_some(),
            "unexpected product version shape: {version}"
        );
        assert!(!version.contains('\0'));
    }

    #[test]
    fn the_account_home_is_absolute_and_matches_the_account_record() {
        let home = account_home().expect("this host has a valid account home");

        // Read the OS account database again instead of comparing with `$HOME`:
        // the release harness runs with a synthetic HOME, which names a private
        // test directory rather than the account's home.
        assert_eq!(home, passwd_home());

        assert!(home.is_absolute());
        assert!(home.components().count() >= 2);
        assert!(!home.to_string_lossy().contains("//"));
    }

    /// The current account's home, read independently of the module under test
    /// and never from the environment. The thread-safe lookup mirrors what the
    /// OS account database reports for this user.
    fn passwd_home() -> PathBuf {
        let mut buffer = vec![0 as libc::c_char; 4096];
        let mut record = std::mem::MaybeUninit::<libc::passwd>::uninit();
        let mut result: *mut libc::passwd = std::ptr::null_mut();
        let status = unsafe {
            libc::getpwuid_r(
                libc::getuid(),
                record.as_mut_ptr(),
                buffer.as_mut_ptr(),
                buffer.len(),
                &mut result,
            )
        };
        assert_eq!(status, 0, "getpwuid_r failed");
        assert!(!result.is_null(), "no account record for this user");
        let record = unsafe { record.assume_init() };
        assert!(!record.pw_dir.is_null(), "account record has no home");
        let bytes = unsafe { std::ffi::CStr::from_ptr(record.pw_dir) }.to_bytes();
        PathBuf::from(OsStr::from_bytes(bytes))
    }

    #[test]
    fn homes_with_traversal_or_repeated_separators_are_refused() {
        assert!(valid_home(Path::new("/Users/example")));
        for refused in [
            "/",
            "relative",
            "/Users/../example",
            "/Users//example",
            "//Users",
        ] {
            assert!(!valid_home(Path::new(refused)), "{refused}");
        }
    }
}
