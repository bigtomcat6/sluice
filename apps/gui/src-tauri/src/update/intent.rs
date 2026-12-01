//! Durable one-operation client-update intent and restart reconciliation.
//!
//! This module exposes no Tauri command, IPC, launcher or WebView entry.
//!
//! One confirmed update is one record in a private directory. The record names
//! the exact old and target App identity, the expected installed bundle path
//! and one explicit phase. It stores no token, URL, response body or download
//! handle. Revisions and an advisory lock make writers serial and let a stale
//! writer fail instead of overwriting a newer intent.
//!
//! Restart is never inferred from bytes on disk. [`IntentStore::reconcile_running`]
//! compares the signed GUI image the kernel is actually running to the exact
//! hashes in the locked record. Only the exact target at the expected path
//! advances a replaced intent to `activated`. The moved-aside old App, a target
//! launched from any other path, or a different build at the expected path leave
//! the intent untouched. A corrupted or unreadable record is reported for
//! recovery and is never rewritten or treated as a reason to schedule work again.
//!
//! One exchange attempt is owned by exactly one writer. [`IntentStore::begin_replace`]
//! takes the advisory lock, writes the `replace_pending` barrier and a durable
//! owner record naming the operation, the barrier revision and the validated
//! backup locator, and keeps the lock until it publishes the outcome or is
//! dropped. While that lock is held no other writer can confirm, advance or
//! begin a replacement, and the public [`IntentStore::advance`] cannot move a
//! pending record to `replaced`, `recovery_required` or `superseded`. A process
//! that dies mid-attempt leaves the barrier plus the owner record, which a later
//! reader reports as an unknown outcome with the backup locator: never a retry
//! and never a fabricated replacement. Publishing an outcome writes the phase
//! record and syncs its directory first; only then is the owner marker settled.
//! A visible or unsynced phase whose record sync failed therefore keeps a
//! `pending` marker, so reconciliation reports recovery and never activates.
//!
//! The state directory is opened component by component with `O_NOFOLLOW`, and
//! every file is opened relative to that descriptor with `O_NOFOLLOW`. Every
//! write path is a private temporary file, `fsync`, `renameat`, then directory
//! `fsync`; a write also syncs the state directory's parent before using it.
//! An unsupported filesystem or an unsafe directory/ACL fails closed.
//!
//! Deliberately absent until the manager wire exists: the frozen
//! `schedule_client_update` request/receipt and the Core applicability captured
//! at confirmation. Adding them needs a new schema value (a reader refuses any
//! other value as corrupt) and must not reschedule from an older record. The
//! caller also owns the checks this module cannot see: verifying the App
//! identity/signature and resolving the running bundle path, observing the
//! installed-directory exchange, and refusing a new update while a previous
//! manager job is not terminal.

use super::install::InstalledUpdate;
#[path = "execution.rs"]
pub(super) mod execution;
pub(crate) use execution::GuiCdHash;
use execution::RunningMatch;
use libc::c_int;
use serde::{Deserialize, Serialize};
use std::{
    ffi::{CString, OsStr},
    fmt, fs,
    io::{self, Read, Write},
    os::{
        fd::{AsRawFd, FromRawFd},
        unix::{ffi::OsStrExt, fs::MetadataExt},
    },
    path::{Component, Path, PathBuf},
};

/// The only record this module reads or writes.
pub const RECORD_FILE: &str = "update-intent.json";
/// Durable evidence of one exchange attempt: its operation, revision and the
/// validated backup locator. Written before the mutating syscall and kept while
/// the backup location may hold the only old App.
pub const OWNER_FILE: &str = ".replace-owner.json";
/// Advisory writer lock, kept beside the record in the private directory.
pub const LOCK_FILE: &str = ".lock";

const LEGACY_SCHEMA: u64 = 1;
const SCHEMA: u64 = 2;
const OWNER_SCHEMA: u64 = 1;
const MAX_RECORD_BYTES: usize = 64 * 1024;
const MAX_OWNER_BYTES: usize = 8 * 1024;
const MAX_PATH_BYTES: usize = 4096;
const TEMP_PREFIX: &str = ".update-intent-";
/// Distinguishes temporary names written in the same clock tick.
static TEMP_SERIAL: std::sync::atomic::AtomicU64 = std::sync::atomic::AtomicU64::new(0);

/// A local error. A later wrapper maps these onto the shared GUI codes; this
/// module stays independent of the command layer.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum IntentError {
    /// The caller built a request this module will not persist.
    InvalidRequest,
    /// Another writer holds the lock; retry after it finishes.
    Busy,
    /// The record changed since the caller read it, or an update is active.
    Conflict,
    /// The record is damaged or was moved by an uncertain operation. Surface
    /// recovery; do not overwrite it and do not schedule work from it.
    RecoveryRequired,
    /// A path, filesystem or ACL this implementation cannot secure.
    Unsupported,
    Io,
}

impl fmt::Display for IntentError {
    fn fmt(&self, formatter: &mut fmt::Formatter<'_>) -> fmt::Result {
        formatter.write_str(match self {
            Self::InvalidRequest => "client update intent request is invalid",
            Self::Busy => "client update intent is locked by another writer",
            Self::Conflict => "client update intent changed or is already active",
            Self::RecoveryRequired => "client update intent requires recovery",
            Self::Unsupported => "client update intent storage is unsupported",
            Self::Io => "client update intent storage failed",
        })
    }
}

impl std::error::Error for IntentError {}

/// The signed identity of one App bundle. Values are compared exactly; there
/// is no normalization that could match a rebuilt or differently signed bundle.
/// A caller fills this in only from a verified bundle's signing authority,
/// identifier, version and build.
#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct AppIdentity {
    team_id: String,
    bundle_id: String,
    version: String,
    build_id: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    gui_cdhash: Option<GuiCdHash>,
}

impl AppIdentity {
    pub fn new(
        team_id: impl Into<String>,
        bundle_id: impl Into<String>,
        version: impl Into<String>,
        build_id: impl Into<String>,
    ) -> Result<Self, IntentError> {
        let identity = Self {
            team_id: team_id.into(),
            bundle_id: bundle_id.into(),
            version: version.into(),
            build_id: build_id.into(),
            gui_cdhash: None,
        };
        identity
            .validate()
            .then_some(identity)
            .ok_or(IntentError::InvalidRequest)
    }

    pub fn team_id(&self) -> &str {
        &self.team_id
    }

    pub fn bundle_id(&self) -> &str {
        &self.bundle_id
    }

    pub fn version(&self) -> &str {
        &self.version
    }

    pub fn build_id(&self) -> &str {
        &self.build_id
    }

    pub(crate) fn with_gui_cdhash(mut self, pin: GuiCdHash) -> Self {
        self.gui_cdhash = Some(pin);
        self
    }

    fn validate(&self) -> bool {
        bounded_token(&self.team_id, 64, b"")
            && bounded_token(&self.bundle_id, 255, b".-_")
            && bounded_token(&self.version, 128, b".-_+")
            && bounded_token(&self.build_id, 160, b".-_+:")
    }
}

/// The single logical phase of a confirmed update.
#[derive(Clone, Copy, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum Phase {
    /// The user confirmed this target; nothing has been replaced.
    Confirmed,
    /// Written immediately before the App directory exchange. Only
    /// [`IntentStore::begin_replace`] writes it, and only its guard may publish
    /// the exchange outcome.
    ReplacePending,
    /// The exchange applied and both parent directories synced. The target may
    /// still fail to start.
    Replaced,
    /// A restart was requested. The request itself proves nothing.
    RestartRequested,
    /// The exact target was observed running from the expected path.
    Activated,
    /// The outcome is uncertain and needs recovery before another update.
    RecoveryRequired,
    /// A different version or path now runs; do not continue this operation.
    Superseded,
}

impl Phase {
    fn can_advance_to(self, next: Self) -> bool {
        // `ReplacePending` is absent on both sides: entering it requires the
        // exchange owner, and leaving it requires that owner's syscall
        // evidence. No public advance may fabricate a pending or published
        // exchange.
        matches!(
            (self, next),
            (Self::Confirmed, Self::Superseded)
                | (Self::Replaced, Self::RestartRequested)
                | (Self::Replaced, Self::RecoveryRequired)
                | (Self::Replaced, Self::Superseded)
                | (Self::RestartRequested, Self::RecoveryRequired)
                | (Self::RestartRequested, Self::Superseded)
        )
    }
}

/// The durable record. Fields stay private so a record can only be produced by
/// `confirm`, `advance`, `reconcile` or a validated read.
#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct IntentRecord {
    schema: u64,
    revision: u64,
    operation_id: String,
    phase: Phase,
    install_path: PathBuf,
    old: AppIdentity,
    target: AppIdentity,
}

impl IntentRecord {
    pub fn revision(&self) -> u64 {
        self.revision
    }

    pub fn operation_id(&self) -> &str {
        &self.operation_id
    }

    pub fn phase(&self) -> Phase {
        self.phase
    }

    pub fn install_path(&self) -> &Path {
        &self.install_path
    }

    pub fn old(&self) -> &AppIdentity {
        &self.old
    }

    pub fn target(&self) -> &AppIdentity {
        &self.target
    }

    fn validate(&self) -> bool {
        let pins_valid = match self.schema {
            LEGACY_SCHEMA => self.old.gui_cdhash.is_none() && self.target.gui_cdhash.is_none(),
            SCHEMA => self.has_gui_pins(),
            _ => false,
        };
        pins_valid
            && self.revision >= 1
            && operation_id_valid(&self.operation_id)
            && normalize_path(&self.install_path).as_deref() == Some(self.install_path.as_path())
            && self.old.validate()
            && self.target.validate()
            && self.old != self.target
    }

    fn gui_pins(&self) -> Option<(GuiCdHash, GuiCdHash)> {
        gui_pins(&self.old, &self.target)
    }

    pub(crate) fn has_gui_pins(&self) -> bool {
        self.gui_pins().is_some()
    }
}

fn gui_pins(old: &AppIdentity, target: &AppIdentity) -> Option<(GuiCdHash, GuiCdHash)> {
    let (old, target) = (old.gui_cdhash?, target.gui_cdhash?);
    (old.is_valid() && target.is_valid() && old != target).then_some((old, target))
}

/// What the state directory currently holds.
#[derive(Clone, Debug, PartialEq, Eq)]
pub enum Inspect {
    /// No record was created yet; normal business continues.
    None,
    Present(Box<IntentRecord>),
    /// Unreadable, unsafe, malformed or semantically invalid. The file is left
    /// exactly as found.
    Corrupt,
}

/// One confirmed update request.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct ConfirmRequest {
    expected_revision: Option<u64>,
    operation_id: String,
    install_path: PathBuf,
    old: AppIdentity,
    target: AppIdentity,
}

impl ConfirmRequest {
    /// A first confirmation passes `None`. Replacing a terminal record passes
    /// the revision the caller just read.
    pub fn new(
        expected_revision: Option<u64>,
        operation_id: impl Into<String>,
        install_path: impl Into<PathBuf>,
        old: AppIdentity,
        target: AppIdentity,
    ) -> Self {
        Self {
            expected_revision,
            operation_id: operation_id.into(),
            install_path: install_path.into(),
            old,
            target,
        }
    }
}

#[derive(Clone, Debug, PartialEq, Eq)]
pub enum Confirmed {
    /// A new record, revision and operation were persisted.
    Created(IntentRecord),
    /// The same exact target and path are already this record. The caller must
    /// use the returned operation instead of starting another logical update.
    Existing(IntentRecord),
}

/// Fixture observation only. Production reaches `execution::prove_running`.
#[cfg(test)]
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct ExecutingApp {
    path: PathBuf,
    identity: AppIdentity,
}

#[cfg(test)]
impl ExecutingApp {
    pub fn fixture(path: impl Into<PathBuf>, identity: AppIdentity) -> Result<Self, IntentError> {
        let path = normalize_path(&path.into()).ok_or(IntentError::InvalidRequest)?;
        if !identity.validate() || identity.gui_cdhash.is_none() {
            return Err(IntentError::InvalidRequest);
        }
        Ok(Self { path, identity })
    }

    pub fn path(&self) -> &Path {
        &self.path
    }

    pub fn identity(&self) -> &AppIdentity {
        &self.identity
    }
}

/// The validated backup locator of one exchange attempt, persisted before the
/// mutating syscall.
///
/// A crash after either rename outcome leaves the old App at exactly this
/// staging path under its staged name, so recovery can present it without
/// retrying the exchange. Values are path-only: no token, URL or release byte.
#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct BackupLocator {
    staging: PathBuf,
    staged: PathBuf,
}

impl BackupLocator {
    /// `staged` must be the single-component App name directly inside
    /// `staging`, exactly as the install exchange names it.
    pub fn new(
        staging: impl Into<PathBuf>,
        staged: impl Into<PathBuf>,
    ) -> Result<Self, IntentError> {
        let staging = staging.into();
        let staged = staged.into();
        let Some(name) = staged.file_name() else {
            return Err(IntentError::InvalidRequest);
        };
        if staged.parent() != Some(staging.as_path())
            || normalize_path(&staging).as_deref() != Some(staging.as_path())
            || name.is_empty()
            || name.as_bytes().contains(&b'/')
            || name.as_bytes().contains(&0)
        {
            return Err(IntentError::InvalidRequest);
        }
        Ok(Self { staging, staged })
    }

    /// The private staging directory that holds the old App after a swap.
    pub fn staging(&self) -> &Path {
        &self.staging
    }

    /// The exact old-App path inside [`Self::staging`].
    pub fn path(&self) -> &Path {
        &self.staged
    }

    fn validate(&self) -> bool {
        Self::new(self.staging.clone(), self.staged.clone()).is_ok()
    }
}

/// How one reserved exchange attempt ended, as far as durable evidence goes.
#[derive(Clone, Copy, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum OwnerOutcome {
    /// Reserved; the process has not published an outcome. A later reader
    /// cannot know whether the syscall ran or whether its names reached disk.
    Pending,
    /// The exchange applied and is durably ordered on disk.
    Applied,
    /// The exchange provably did not change either name. The barrier stands and
    /// nothing may retry it.
    NotApplied,
    /// The exchange applied but is not durably ordered on disk, or its result
    /// could not be established. Recovery must present the backup, never retry.
    Uncertain,
}

/// Durable proof that exactly one process owns the exchange that follows one
/// pending barrier.
///
/// Written under the advisory lock before the syscall, and kept while it still
/// carries information the record phase cannot: an open attempt, or a proven
/// not-applied barrier that no phase expresses. The exact operation ID, barrier
/// revision and backup locator are recorded so a later reader can tell which
/// attempt is unresolved. No credentials, URLs or release bytes are stored.
#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct ReplaceOwner {
    schema: u64,
    revision: u64,
    operation_id: String,
    outcome: OwnerOutcome,
    backup: BackupLocator,
}

impl ReplaceOwner {
    /// The `replace_pending` revision this owner reserved.
    pub fn revision(&self) -> u64 {
        self.revision
    }

    pub fn operation_id(&self) -> &str {
        &self.operation_id
    }

    pub fn outcome(&self) -> OwnerOutcome {
        self.outcome
    }

    pub fn backup(&self) -> &BackupLocator {
        &self.backup
    }

    fn validate(&self) -> bool {
        self.schema == OWNER_SCHEMA
            && self.revision >= 2
            && operation_id_valid(&self.operation_id)
            && self.backup.validate()
    }
}

/// The exclusive right to run one exchange and publish its outcome.
///
/// Created by [`IntentStore::begin_replace`], which holds the advisory lock for
/// this value's whole lifetime. Dropping it without [`Self::publish`] (a crash,
/// an early return or an unwinding panic) leaves the barrier and a `pending`
/// owner record in place, so a later reader reports an unknown outcome instead
/// of retrying or inventing one.
pub struct ReplaceGuard {
    directory: fs::File,
    // The advisory lock. Declared last so it is released after nothing else in
    // this value touches the record.
    _lock: fs::File,
    pending: IntentRecord,
    owner: ReplaceOwner,
}

/// One-shot proof of a successful install after both exchange parents synced.
/// Observations, `InstallError` and persisted owner outcomes cannot create it.
pub(crate) struct SyncedInstall {
    install_path: PathBuf,
    backup: BackupLocator,
}

impl SyncedInstall {
    pub(crate) fn from_installed(installed: InstalledUpdate) -> Self {
        Self {
            install_path: installed.old_app().bound().app_path().to_path_buf(),
            backup: BackupLocator {
                staging: installed.staging_path().to_path_buf(),
                staged: installed.backup_path(),
            },
        }
    }

    #[cfg(test)]
    pub(crate) fn fixture(install_path: impl Into<PathBuf>, backup: BackupLocator) -> Self {
        Self {
            install_path: install_path.into(),
            backup,
        }
    }
}

/// The outcomes an exchange owner may publish. Only the success path takes
/// typed install evidence; both other outcomes block restart and retries.
pub(crate) enum ReplaceOutcome {
    Installed(SyncedInstall),
    /// The exchange provably did not happen. The barrier stays in place because
    /// no phase expresses "still pending", and the owner record keeps that proof
    /// so the reserved backup locator is not silently reused.
    NotApplied,
    /// Disk facts or the return value leave the outcome open.
    Uncertain,
}

impl ReplaceGuard {
    /// The durable `replace_pending` record this guard owns.
    pub fn pending(&self) -> &IntentRecord {
        &self.pending
    }

    /// The backup locator reserved before the syscall.
    pub fn backup(&self) -> &BackupLocator {
        &self.owner.backup
    }

    /// Publish the exchange evidence, release the guard and settle the owner
    /// record.
    ///
    /// The phase record is written and synced first. Only then is the owner
    /// outcome published, because that marker is what makes a recorded
    /// replacement eligible for activation. A write error must be reported as
    /// unrecorded, never retried. A phase whose owner marker was not published
    /// is still a recovery case.
    pub(crate) fn publish(self, outcome: ReplaceOutcome) -> Result<PublishedReplace, IntentError> {
        if self.pending.phase != Phase::ReplacePending
            || self.pending.operation_id != self.owner.operation_id
            || self.pending.revision != self.owner.revision
        {
            return Err(IntentError::Conflict);
        }
        // Re-read under the still-held lock. The owner is the only writer, so a
        // different record means something violated the guard; refuse to
        // publish over it.
        let current = match read_stored(&self.directory)? {
            Stored::Corrupt => return Err(IntentError::RecoveryRequired),
            Stored::None => return Err(IntentError::Conflict),
            Stored::Valid(record) => *record,
        };
        if current.revision != self.owner.revision
            || current.operation_id != self.owner.operation_id
            || current.phase != Phase::ReplacePending
            || self.owner.outcome != OwnerOutcome::Pending
        {
            return Err(IntentError::Conflict);
        }
        let (phase, outcome) = match outcome {
            ReplaceOutcome::Installed(installed) => {
                if installed.install_path != current.install_path
                    || installed.backup != self.owner.backup
                {
                    return Err(IntentError::Conflict);
                }
                (Some(Phase::Replaced), OwnerOutcome::Applied)
            }
            ReplaceOutcome::Uncertain => (Some(Phase::RecoveryRequired), OwnerOutcome::Uncertain),
            ReplaceOutcome::NotApplied => (None, OwnerOutcome::NotApplied),
        };
        let record = match phase {
            // `ReplacePending -> Replaced | RecoveryRequired` is the owner's own
            // transition; `can_advance_to` deliberately omits it for public
            // writers, so the phase is re-validated by construction here.
            Some(phase) => {
                let next = IntentRecord {
                    revision: next_revision(Some(&current))?,
                    phase,
                    ..current
                };
                // The record is the durable outcome and is synced by
                // `write_record` before this returns. A visible record whose
                // directory sync failed must never gain an activation-eligible
                // owner marker: leave the reserved owner `pending` so every
                // reader still reports recovery and keeps the backup locator.
                write_record(&self.directory, &next)?;
                next
            }
            None => current,
        };
        // Publish the owner marker only after the phase record is proven
        // durable. If this final write is ambiguous, the record it follows is
        // already durable; eligibility never rests on this write's error
        // alone. A failure here leaves the record and the `pending` owner,
        // which readers fail closed to recovery rather than activation.
        write_owner(
            &self.directory,
            &ReplaceOwner {
                outcome,
                ..self.owner.clone()
            },
        )?;
        Ok(PublishedReplace { phase, record })
    }
}

impl Drop for ReplaceGuard {
    fn drop(&mut self) {
        // A failed or unpublished attempt keeps its reserved owner record and
        // whatever phase write completed, so the outcome is unknown or open.
        // Recovery presents the reserved backup locator, and nothing may retry
        // the exchange.
    }
}

/// What an owner published. `phase` is `None` for a proven not-applied
/// exchange, where the barrier deliberately remains.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct PublishedReplace {
    phase: Option<Phase>,
    record: IntentRecord,
}

impl PublishedReplace {
    /// The phase written, or `None` when the proven not-applied barrier stands.
    pub fn phase(&self) -> Option<Phase> {
        self.phase
    }

    /// The last durable record.
    pub fn record(&self) -> &IntentRecord {
        &self.record
    }
}

#[derive(Clone, Debug, PartialEq, Eq)]
pub enum ReconcileOutcome {
    /// Nothing was confirmed before; start normal startup behavior.
    NoIntent,
    /// This call verified the exact target and persisted `activated`.
    Activated,
    /// The same exact target at the expected path already activated. Do not
    /// create another operation or reschedule its work.
    AlreadyActivated,
    /// The old App runs, including from the backup name after a replace.
    OldStillRunning,
    /// The target identity runs from another path, or an unknown App does
    /// while the expected path holds something else.
    WrongInstallPath,
    /// The expected path runs a different identity (another build).
    UnexpectedBuild,
    /// The target runs at the expected path but no replace was recorded yet.
    NotYetReplaced,
    /// A different version or path runs after activation.
    Superseded,
    /// The record is damaged or its outcome is uncertain. Surface recovery and
    /// do not schedule from it.
    RecoveryRequired,
    /// An exchange attempt was reserved and never published: the process
    /// stopped before or during the exchange. The backup locator names where
    /// the old App is if the exchange applied. Surface recovery; never retry.
    ReplaceOutcomeUnknown,
    /// The exchange provably did not happen. The barrier remains and no phase
    /// expresses it, so this is a recovery case, not a retry.
    ReplaceNotApplied,
}

/// Result of startup reconciliation. `operation_id` and `revision` are absent
/// only when no usable record exists.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct ReconcileReport {
    outcome: ReconcileOutcome,
    operation_id: Option<String>,
    revision: Option<u64>,
    backup: Option<BackupLocator>,
}

impl ReconcileReport {
    pub fn outcome(&self) -> &ReconcileOutcome {
        &self.outcome
    }

    pub fn operation_id(&self) -> Option<&str> {
        self.operation_id.as_deref()
    }

    pub fn revision(&self) -> Option<u64> {
        self.revision
    }

    /// Where the old App may be after an exchange attempt, when the durable
    /// owner record still names this operation and revision.
    pub fn backup(&self) -> Option<&BackupLocator> {
        self.backup.as_ref()
    }
}

/// The private directory holding the record and its lock.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct IntentStore {
    root: PathBuf,
}

impl IntentStore {
    /// `root` is the dedicated private directory, not the record file. It is
    /// created with mode 0700 on first write; reads do not create it.
    pub fn new(root: impl Into<PathBuf>) -> Result<Self, IntentError> {
        let root = root.into();
        if !valid_absolute_path(&root) || root.components().count() < 2 {
            return Err(IntentError::InvalidRequest);
        }
        Ok(Self { root })
    }

    /// Read-only inspection. Missing means no intent; anything unsafe or
    /// malformed means corruption.
    pub fn inspect(&self) -> Result<Inspect, IntentError> {
        let Some(directory) = open_private_directory(&self.root, DirectoryUse::Read)? else {
            return Ok(Inspect::None);
        };
        Ok(match read_stored(&directory)? {
            Stored::None => Inspect::None,
            Stored::Valid(record) => Inspect::Present(record),
            Stored::Corrupt => Inspect::Corrupt,
        })
    }

    /// Persist one confirmed operation. Repeating the same exact target and
    /// path returns the existing record without writing or creating a second
    /// operation. A different target cannot replace an active intent; a
    /// terminal one requires the revision the caller read.
    pub fn confirm(&self, request: ConfirmRequest) -> Result<Confirmed, IntentError> {
        let install_path =
            normalize_path(&request.install_path).ok_or(IntentError::InvalidRequest)?;
        if !operation_id_valid(&request.operation_id)
            || request.expected_revision == Some(0)
            || !request.old.validate()
            || !request.target.validate()
            || request.old == request.target
            || gui_pins(&request.old, &request.target).is_none()
        {
            return Err(IntentError::InvalidRequest);
        }
        let directory = open_private_directory(&self.root, DirectoryUse::Create)?
            .ok_or(IntentError::Unsupported)?;
        let _lock = lock_exclusive(&directory)?;
        let current = match read_stored(&directory)? {
            Stored::Corrupt => return Err(IntentError::RecoveryRequired),
            Stored::None => None,
            Stored::Valid(record) => Some(*record),
        };
        if let Some(current) = &current {
            let same = current.target == request.target && current.install_path == install_path;
            // A pending barrier is an exchange attempt with no published
            // outcome. Treating it as "the same logical update" would invite a
            // caller to continue a possibly half-executed exchange.
            if same && current.phase == Phase::ReplacePending {
                return Err(IntentError::RecoveryRequired);
            }
            if same && !matches!(current.phase, Phase::Superseded | Phase::RecoveryRequired) {
                return Ok(Confirmed::Existing(current.clone()));
            }
            // A superseded or completed operation may be replaced by a new
            // confirmation, but only at the revision the caller just read. An
            // uncertain outcome must be resolved explicitly first: rewriting
            // it would hide whether the previous exchange happened.
            let replaceable = matches!(current.phase, Phase::Activated | Phase::Superseded);
            if !replaceable
                || request.expected_revision != Some(current.revision)
                // Reusing the operation ID would make this record and the
                // previous manager job indistinguishable during reconciliation.
                || request.operation_id == current.operation_id
            {
                return Err(IntentError::Conflict);
            }
        } else if request.expected_revision.is_some() {
            return Err(IntentError::Conflict);
        }
        let record = IntentRecord {
            schema: SCHEMA,
            revision: next_revision(current.as_ref())?,
            operation_id: request.operation_id,
            phase: Phase::Confirmed,
            install_path,
            old: request.old,
            target: request.target,
        };
        // Only discard the completed operation's locator. Even a terminal
        // phase must not hide evidence of an unresolved attempt.
        if let Some(owner) = read_owner(&directory)? {
            if owner.outcome != OwnerOutcome::Applied
                || current.is_none_or(|record| record.operation_id != owner.operation_id)
            {
                return Err(IntentError::RecoveryRequired);
            }
            remove_owner(&directory)?;
        }
        write_record(&directory, &record)?;
        Ok(Confirmed::Created(record))
    }

    /// Advance one explicit phase on a record no exchange owns.
    ///
    /// `Activated` is intentionally unreachable here: only [`Self::reconcile`]
    /// may confirm a restart from the executing image. `ReplacePending` is
    /// intentionally unreachable in both directions: entering it requires
    /// [`Self::begin_replace`]'s owner, and no caller may fabricate a
    /// replacement from the barrier.
    pub fn advance(
        &self,
        expected_revision: u64,
        phase: Phase,
    ) -> Result<IntentRecord, IntentError> {
        if expected_revision == 0 || matches!(phase, Phase::Activated | Phase::ReplacePending) {
            return Err(IntentError::InvalidRequest);
        }
        let directory = open_private_directory(&self.root, DirectoryUse::Write)?
            .ok_or(IntentError::Conflict)?;
        let _lock = lock_exclusive(&directory)?;
        let current = match read_stored(&directory)? {
            Stored::Corrupt => return Err(IntentError::RecoveryRequired),
            Stored::None => return Err(IntentError::InvalidRequest),
            Stored::Valid(record) => *record,
        };
        if current.revision != expected_revision {
            return Err(IntentError::Conflict);
        }
        if !current.phase.can_advance_to(phase) {
            return Err(IntentError::InvalidRequest);
        }
        let next = IntentRecord {
            revision: next_revision(Some(&current))?,
            phase,
            ..current
        };
        write_record(&directory, &next)?;
        Ok(next)
    }

    /// Open one exchange attempt for the exact confirmed operation and the
    /// backup locator validated before the syscall.
    ///
    /// This writes the `replace_pending` barrier and the durable owner record
    /// and then keeps the advisory lock for the guard's lifetime, so no second
    /// writer can confirm, advance or begin another exchange while the attempt
    /// is open. The returned guard is the only way to publish `replaced`,
    /// `recovery_required` or a standing not-applied barrier for this attempt.
    pub fn begin_replace(
        &self,
        operation_id: &str,
        expected_revision: u64,
        backup: BackupLocator,
    ) -> Result<ReplaceGuard, IntentError> {
        if !operation_id_valid(operation_id) || expected_revision == 0 || !backup.validate() {
            return Err(IntentError::InvalidRequest);
        }
        let directory = open_private_directory(&self.root, DirectoryUse::Write)?
            .ok_or(IntentError::Conflict)?;
        let lock = lock_exclusive(&directory)?;
        let current = match read_stored(&directory)? {
            Stored::Corrupt => return Err(IntentError::RecoveryRequired),
            Stored::None => return Err(IntentError::Conflict),
            Stored::Valid(record) => *record,
        };
        if current.revision != expected_revision
            || current.operation_id != operation_id
            || current.phase != Phase::Confirmed
        {
            return Err(IntentError::Conflict);
        }
        if !current.has_gui_pins() {
            return Err(IntentError::RecoveryRequired);
        }
        // An owner record belongs to the one operation that reserved it. A
        // different operation's settled attempt must not block this one; the
        // operation's own unresolved attempt must.
        if read_owner(&directory)?.is_some_and(|owner| owner.operation_id == current.operation_id) {
            return Err(IntentError::Conflict);
        }
        let pending = IntentRecord {
            revision: next_revision(Some(&current))?,
            phase: Phase::ReplacePending,
            ..current
        };
        write_record(&directory, &pending)?;
        let owner = ReplaceOwner {
            schema: OWNER_SCHEMA,
            revision: pending.revision,
            operation_id: operation_id.to_owned(),
            outcome: OwnerOutcome::Pending,
            backup,
        };
        // The barrier is durable before the owner record, and both are durable
        // before the caller can reach the syscall. A crash between them leaves a
        // pending record with no owner, which recovery still reports as unknown
        // rather than retrying; an error here leaves the barrier rather than
        // pretending the attempt never started.
        write_owner(&directory, &owner)?;
        Ok(ReplaceGuard {
            directory,
            _lock: lock,
            pending,
            owner,
        })
    }

    /// Read-only inspection of a reserved exchange attempt that no running
    /// process owns. A live guard holds the advisory lock, so this reports
    /// `Busy` instead of misreading an attempt that is still in progress. The
    /// lock file may be created if the directory already exists.
    pub fn outstanding_replace(&self) -> Result<Option<ReplaceOwner>, IntentError> {
        let Some(directory) = open_private_directory(&self.root, DirectoryUse::Write)? else {
            return Ok(None);
        };
        let _lock = lock_exclusive(&directory)?;
        read_owner(&directory)
    }

    /// The evidence provider sees only the pins from the record held under
    /// the writer lock. No caller can substitute a path or pin in production.
    pub(crate) fn reconcile_running(&self) -> Result<ReconcileReport, IntentError> {
        self.reconcile_with(execution::prove_running)
    }

    #[cfg(test)]
    pub fn reconcile(&self, executing: &ExecutingApp) -> Result<ReconcileReport, IntentError> {
        self.reconcile_fixture(
            &executing.path.join(super::bundle::GUI_PATH),
            executing.identity.gui_cdhash,
        )
    }

    #[cfg(test)]
    pub(crate) fn reconcile_fixture(
        &self,
        executable: &Path,
        observed: Option<GuiCdHash>,
    ) -> Result<ReconcileReport, IntentError> {
        self.reconcile_with(|bundle, old, target| {
            execution::classify(executable, bundle, old, target, |pin| {
                observed.is_some() && (pin.is_none() || observed == pin)
            })
        })
    }

    fn reconcile_with(
        &self,
        prove: impl FnOnce(&Path, GuiCdHash, GuiCdHash) -> RunningMatch,
    ) -> Result<ReconcileReport, IntentError> {
        let Some(directory) = open_private_directory(&self.root, DirectoryUse::Write)? else {
            return Ok(report(ReconcileOutcome::NoIntent, None, None));
        };
        let _lock = lock_exclusive(&directory)?;
        let record = match read_stored(&directory)? {
            Stored::None => return Ok(report(ReconcileOutcome::NoIntent, None, None)),
            Stored::Corrupt => return Ok(report(ReconcileOutcome::RecoveryRequired, None, None)),
            Stored::Valid(record) => *record,
        };
        let owner = read_owner(&directory)?;
        // An owner record only speaks for the operation it named, and one
        // operation has at most one exchange attempt. It explains where that
        // attempt's backup is; the record phase says how far it got.
        let owned = owner.filter(|owner| owner.operation_id == record.operation_id);
        if record.phase == Phase::Superseded {
            return Ok(report(ReconcileOutcome::Superseded, Some(record), None));
        }
        if record.phase == Phase::ReplacePending {
            // The reserved attempt never published a phase. An owner that
            // recorded a proven not-applied exchange may say so; a still-open
            // owner reports the reserved backup and an unknown outcome. A
            // missing owner is not evidence that nothing happened, so it always
            // fails closed to unknown.
            let (outcome, backup) = match owned {
                Some(owner) => match owner.outcome {
                    OwnerOutcome::NotApplied => (ReconcileOutcome::ReplaceNotApplied, None),
                    OwnerOutcome::Pending => {
                        (ReconcileOutcome::ReplaceOutcomeUnknown, Some(owner.backup))
                    }
                    // A settled owner without its phase is not an outcome: the
                    // phase write either did not happen or did not complete,
                    // and the locator stays authoritative for recovery.
                    OwnerOutcome::Applied | OwnerOutcome::Uncertain => {
                        (ReconcileOutcome::ReplaceOutcomeUnknown, Some(owner.backup))
                    }
                },
                None => (ReconcileOutcome::ReplaceOutcomeUnknown, None),
            };
            return Ok(report(outcome, Some(record), backup));
        }
        if record.phase == Phase::RecoveryRequired {
            return Ok(report(
                ReconcileOutcome::RecoveryRequired,
                Some(record),
                owned.map(|owner| owner.backup),
            ));
        }
        let Some((old, target)) = record.gui_pins() else {
            return Ok(report(
                ReconcileOutcome::RecoveryRequired,
                Some(record),
                owned.map(|owner| owner.backup),
            ));
        };
        let delta = match record.phase {
            Phase::Replaced => Some(1),
            Phase::RestartRequested => Some(2),
            _ => None,
        };
        if delta.is_some_and(|delta| {
            !owned.as_ref().is_some_and(|owner| {
                owner.outcome == OwnerOutcome::Applied
                    && owner.revision.checked_add(delta) == Some(record.revision)
            })
        }) {
            return Ok(report(
                ReconcileOutcome::RecoveryRequired,
                Some(record),
                owned.map(|owner| owner.backup),
            ));
        }
        let running = prove(&record.install_path, old, target);
        if record.phase == Phase::Activated {
            if running == RunningMatch::Target {
                return Ok(report(
                    ReconcileOutcome::AlreadyActivated,
                    Some(record),
                    None,
                ));
            }
            if running == RunningMatch::OtherSigned {
                let next = IntentRecord {
                    revision: next_revision(Some(&record))?,
                    phase: Phase::Superseded,
                    ..record
                };
                write_record(&directory, &next)?;
                return Ok(report(ReconcileOutcome::Superseded, Some(next), None));
            }
        }
        let refusal = match running {
            RunningMatch::Old => Some(ReconcileOutcome::OldStillRunning),
            RunningMatch::OtherSigned | RunningMatch::Unverified => {
                Some(ReconcileOutcome::UnexpectedBuild)
            }
            RunningMatch::WrongPath => Some(ReconcileOutcome::WrongInstallPath),
            RunningMatch::Unavailable => Some(ReconcileOutcome::RecoveryRequired),
            RunningMatch::Target => None,
        };
        if let Some(outcome) = refusal {
            return Ok(report(
                outcome,
                Some(record),
                owned.map(|owner| owner.backup),
            ));
        }
        if !matches!(record.phase, Phase::Replaced | Phase::RestartRequested) {
            return Ok(report(ReconcileOutcome::NotYetReplaced, Some(record), None));
        }
        let next = IntentRecord {
            revision: next_revision(Some(&record))?,
            phase: Phase::Activated,
            ..record
        };
        write_record(&directory, &next)?;
        Ok(report(ReconcileOutcome::Activated, Some(next), None))
    }
}

fn report(
    outcome: ReconcileOutcome,
    record: Option<IntentRecord>,
    backup: Option<BackupLocator>,
) -> ReconcileReport {
    ReconcileReport {
        outcome,
        operation_id: record.as_ref().map(|value| value.operation_id.clone()),
        revision: record.as_ref().map(|value| value.revision),
        backup,
    }
}

fn next_revision(current: Option<&IntentRecord>) -> Result<u64, IntentError> {
    match current {
        None => Ok(1),
        Some(record) => record.revision.checked_add(1).ok_or(IntentError::Io),
    }
}

fn bounded_token(value: &str, max: usize, extra: &[u8]) -> bool {
    !value.is_empty()
        && value.len() <= max
        && value
            .bytes()
            .all(|byte| byte.is_ascii_alphanumeric() || extra.contains(&byte))
}

fn operation_id_valid(value: &str) -> bool {
    (16..=128).contains(&value.len()) && bounded_token(value, 128, b".-_:")
}

/// Absolute, already-normalized, UTF-8 and free of traversal. The bundle name
/// is the final component; `/` alone is not an install path.
fn valid_absolute_path(path: &Path) -> bool {
    path.is_absolute()
        && path.to_str().is_some_and(|text| {
            !text.is_empty()
                && text.len() <= MAX_PATH_BYTES
                && !text.as_bytes().contains(&0)
                && !text.as_bytes().windows(2).any(|pair| pair == b"//")
                && !text.as_bytes().windows(3).any(|part| part == b"/./")
        })
        && !path.components().any(|part| {
            matches!(
                part,
                Component::CurDir | Component::ParentDir | Component::Prefix(_)
            )
        })
}

/// Rebuild the path from its components so persisted and observed paths are
/// compared in one textual form.
fn normalize_path(path: &Path) -> Option<PathBuf> {
    if !path.is_absolute() || !valid_absolute_path(path) {
        return None;
    }
    let mut normalized = PathBuf::from("/");
    for part in path.components() {
        match part {
            Component::RootDir => {}
            Component::Normal(name) => normalized.push(name),
            Component::CurDir | Component::ParentDir | Component::Prefix(_) => return None,
        }
    }
    (normalized.components().count() >= 2 && normalized.to_str().is_some()).then_some(normalized)
}

#[derive(Clone, Copy, PartialEq, Eq)]
enum DirectoryUse {
    Read,
    Write,
    Create,
}

/// Open the absolute state directory component by component with `O_NOFOLLOW`.
///
/// A missing directory is created only with `DirectoryUse::Create`, and only as the
/// last component: a missing ancestor is a different layout than this module
/// expects, so it fails closed instead of building a tree the App never chose.
/// The final component must be owned by this user and not group/other
/// writable; every earlier component must be root-owned or owned by this user
/// with the same write restriction. An extended ACL that grants another
/// principal write authority fails closed.
fn open_private_directory(
    root: &Path,
    mode: DirectoryUse,
) -> Result<Option<fs::File>, IntentError> {
    open_private_directory_with(root, mode, fsync_directory)
}

fn open_private_directory_with(
    root: &Path,
    mode: DirectoryUse,
    sync_parent: impl Fn(&fs::File) -> Result<(), IntentError>,
) -> Result<Option<fs::File>, IntentError> {
    if !valid_absolute_path(root) {
        return Err(IntentError::InvalidRequest);
    }
    let root_directory = fs::File::open("/").map_err(|_| IntentError::Io)?;
    let root_metadata = root_directory.metadata().map_err(|_| IntentError::Io)?;
    let current_uid = unsafe { libc::geteuid() };
    if !trusted_intermediate(&root_metadata, current_uid) || !acl_is_safe(&root_directory) {
        return Err(IntentError::Unsupported);
    }
    let parts: Vec<_> = root.components().skip(1).collect();
    if parts.is_empty() {
        return Err(IntentError::InvalidRequest);
    }
    let mut directory = root_directory;
    for (index, part) in parts.iter().enumerate() {
        let Component::Normal(name) = part else {
            return Err(IntentError::InvalidRequest);
        };
        let last = index + 1 == parts.len();
        let opened = match open_at_directory(&directory, name) {
            Ok(opened) => opened,
            Err(error)
                if error.kind() == io::ErrorKind::NotFound
                    && last
                    && mode == DirectoryUse::Create =>
            {
                create_directory_at(&directory, name)?;
                open_at_directory(&directory, name).map_err(|_| IntentError::Unsupported)?
            }
            Err(error) if error.kind() == io::ErrorKind::NotFound && last => return Ok(None),
            // A missing ancestor, a symlink, a name that is not a directory or
            // an unreadable component all mean this layout is not ours.
            Err(error) if error.kind() == io::ErrorKind::PermissionDenied => {
                return Err(IntentError::Unsupported)
            }
            Err(_) => return Err(IntentError::Unsupported),
        };
        let metadata = opened.metadata().map_err(|_| IntentError::Io)?;
        let trusted = if last {
            metadata.is_dir() && metadata.uid() == current_uid && metadata.mode() & 0o077 == 0
        } else {
            trusted_intermediate(&metadata, current_uid)
        };
        if !trusted || !acl_is_safe(&opened) {
            return Err(IntentError::Unsupported);
        }
        if last && mode != DirectoryUse::Read {
            // An existing name may have been created by a writer that never
            // synced the parent. Sync before using the name for any write.
            sync_parent(&directory)?;
        }
        directory = opened;
    }
    Ok(Some(directory))
}

fn trusted_intermediate(metadata: &fs::Metadata, current_uid: u32) -> bool {
    metadata.is_dir()
        && (metadata.uid() == 0 || metadata.uid() == current_uid)
        && metadata.mode() & 0o022 == 0
}

fn create_directory_at(parent: &fs::File, name: &OsStr) -> Result<(), IntentError> {
    let name = c_name(name)?;
    loop {
        if unsafe { libc::mkdirat(parent.as_raw_fd(), name.as_ptr(), 0o700) } == 0 {
            return Ok(());
        }
        let error = io::Error::last_os_error();
        match error.raw_os_error() {
            Some(libc::EEXIST) => return Ok(()),
            Some(libc::EINTR) => continue,
            _ => return Err(IntentError::Io),
        }
    }
}

fn open_at_directory(parent: &fs::File, name: &OsStr) -> io::Result<fs::File> {
    let name = c_name_raw(name)?;
    let fd = unsafe {
        libc::openat(
            parent.as_raw_fd(),
            name.as_ptr(),
            libc::O_RDONLY | libc::O_DIRECTORY | libc::O_NOFOLLOW | libc::O_CLOEXEC,
            0,
        )
    };
    if fd < 0 {
        return Err(io::Error::last_os_error());
    }
    Ok(unsafe { fs::File::from_raw_fd(fd) })
}

fn open_at(parent: &fs::File, name: &OsStr, flags: c_int, mode: u32) -> io::Result<fs::File> {
    let name = c_name_raw(name)?;
    let fd = unsafe { libc::openat(parent.as_raw_fd(), name.as_ptr(), flags, mode) };
    if fd < 0 {
        return Err(io::Error::last_os_error());
    }
    Ok(unsafe { fs::File::from_raw_fd(fd) })
}

fn c_name(name: &OsStr) -> Result<CString, IntentError> {
    c_name_raw(name).map_err(|_| IntentError::InvalidRequest)
}

fn c_name_raw(name: &OsStr) -> io::Result<CString> {
    if name.is_empty()
        || name == OsStr::new(".")
        || name == OsStr::new("..")
        || name.as_bytes().contains(&b'/')
        || name.as_bytes().contains(&0)
    {
        return Err(io::Error::from(io::ErrorKind::InvalidInput));
    }
    CString::new(name.as_bytes()).map_err(|_| io::Error::from(io::ErrorKind::InvalidInput))
}

fn lock_exclusive(directory: &fs::File) -> Result<fs::File, IntentError> {
    // A newly created lock file must be durable before the barrier it guards,
    // so creation is a separate path that syncs the directory. An existing
    // lock file needs no further directory write.
    let lock = match open_at(
        directory,
        OsStr::new(LOCK_FILE),
        libc::O_RDWR | libc::O_NOFOLLOW | libc::O_CLOEXEC | libc::O_NONBLOCK,
        0,
    ) {
        Ok(lock) => lock,
        Err(error) if error.kind() == io::ErrorKind::NotFound => {
            match open_at(
                directory,
                OsStr::new(LOCK_FILE),
                libc::O_RDWR
                    | libc::O_CREAT
                    | libc::O_EXCL
                    | libc::O_NOFOLLOW
                    | libc::O_CLOEXEC
                    | libc::O_NONBLOCK,
                0o600,
            ) {
                Ok(lock) => {
                    let metadata = lock.metadata().map_err(|_| IntentError::Io)?;
                    if !metadata.is_file() || metadata.uid() != unsafe { libc::geteuid() } {
                        return Err(IntentError::Unsupported);
                    }
                    if unsafe { libc::fchmod(lock.as_raw_fd(), 0o600) } != 0 {
                        return Err(IntentError::Io);
                    }
                    fsync_directory(directory)?;
                    lock
                }
                // Another process created it first: use that file after the
                // same ownership checks below.
                Err(error) if error.kind() == io::ErrorKind::AlreadyExists => open_at(
                    directory,
                    OsStr::new(LOCK_FILE),
                    libc::O_RDWR | libc::O_NOFOLLOW | libc::O_CLOEXEC | libc::O_NONBLOCK,
                    0,
                )
                .map_err(|_| IntentError::Io)?,
                Err(_) => return Err(IntentError::Io),
            }
        }
        Err(_) => return Err(IntentError::Io),
    };
    let metadata = lock.metadata().map_err(|_| IntentError::Io)?;
    if !metadata.is_file()
        || metadata.uid() != unsafe { libc::geteuid() }
        || metadata.mode() & 0o077 != 0
        || !acl_is_safe(&lock)
    {
        return Err(IntentError::Unsupported);
    }
    loop {
        let result = unsafe { libc::flock(lock.as_raw_fd(), libc::LOCK_EX | libc::LOCK_NB) };
        if result == 0 {
            return Ok(lock);
        }
        let error = io::Error::last_os_error();
        match error.raw_os_error() {
            Some(libc::EWOULDBLOCK) => return Err(IntentError::Busy),
            Some(libc::EINTR) => continue,
            _ => return Err(IntentError::Io),
        }
    }
}

enum Stored {
    None,
    Valid(Box<IntentRecord>),
    Corrupt,
}

fn read_stored(directory: &fs::File) -> Result<Stored, IntentError> {
    let file = match open_at(
        directory,
        OsStr::new(RECORD_FILE),
        libc::O_RDONLY | libc::O_NOFOLLOW | libc::O_CLOEXEC | libc::O_NONBLOCK,
        0,
    ) {
        Ok(file) => file,
        Err(error) if error.kind() == io::ErrorKind::NotFound => return Ok(Stored::None),
        Err(_) => return Ok(Stored::Corrupt),
    };
    let metadata = match file.metadata() {
        Ok(metadata) => metadata,
        Err(_) => return Ok(Stored::Corrupt),
    };
    if !metadata.is_file()
        || metadata.uid() != unsafe { libc::geteuid() }
        || metadata.mode() & 0o077 != 0
        || metadata.nlink() != 1
        || metadata.len() > MAX_RECORD_BYTES as u64
        || !acl_is_safe(&file)
    {
        return Ok(Stored::Corrupt);
    }
    let mut raw = Vec::with_capacity(metadata.len() as usize);
    let mut bounded = (&file).take(MAX_RECORD_BYTES as u64 + 1);
    if bounded.read_to_end(&mut raw).is_err() || raw.len() > MAX_RECORD_BYTES {
        return Ok(Stored::Corrupt);
    }
    let record: IntentRecord = match serde_json::from_slice(&raw) {
        Ok(record) => record,
        Err(_) => return Ok(Stored::Corrupt),
    };
    Ok(if record.validate() {
        Stored::Valid(Box::new(record))
    } else {
        Stored::Corrupt
    })
}

fn write_record(directory: &fs::File, record: &IntentRecord) -> Result<(), IntentError> {
    if !record.validate() {
        return Err(IntentError::InvalidRequest);
    }
    let raw = serde_json::to_vec(record).map_err(|_| IntentError::InvalidRequest)?;
    write_json(directory, RECORD_FILE, &raw, MAX_RECORD_BYTES)
}

fn read_owner(directory: &fs::File) -> Result<Option<ReplaceOwner>, IntentError> {
    let (metadata, file) = match open_private_file(directory, OWNER_FILE, MAX_OWNER_BYTES)? {
        Some(opened) => opened,
        None => return Ok(None),
    };
    let mut raw = Vec::with_capacity(metadata.len() as usize);
    let mut bounded = (&file).take(MAX_OWNER_BYTES as u64 + 1);
    if bounded.read_to_end(&mut raw).is_err() || raw.len() > MAX_OWNER_BYTES {
        return Err(IntentError::RecoveryRequired);
    }
    let Ok(owner) = serde_json::from_slice::<ReplaceOwner>(&raw) else {
        return Err(IntentError::RecoveryRequired);
    };
    // A damaged owner record cannot authorize or explain an attempt; fail
    // closed instead of guessing which exchange it belonged to.
    if !owner.validate() {
        return Err(IntentError::RecoveryRequired);
    }
    Ok(Some(owner))
}

fn write_owner(directory: &fs::File, owner: &ReplaceOwner) -> Result<(), IntentError> {
    if !owner.validate() {
        return Err(IntentError::InvalidRequest);
    }
    let raw = serde_json::to_vec(owner).map_err(|_| IntentError::InvalidRequest)?;
    write_json(directory, OWNER_FILE, &raw, MAX_OWNER_BYTES)
}

fn remove_owner(directory: &fs::File) -> Result<(), IntentError> {
    match unlink_at(directory, OsStr::new(OWNER_FILE)) {
        Ok(()) => fsync_directory(directory),
        Err(error) if error.kind() == io::ErrorKind::NotFound => Ok(()),
        Err(_) => Err(IntentError::Io),
    }
}

// Test-only failure for the directory sync after a record rename. The rename
// stays visible in this process, matching an `fsync` that failed before the
// new name was proven durable. Thread-local so parallel tests cannot inject
// into another fixture's write.
#[cfg(test)]
thread_local! {
    static FAIL_RECORD_DIRECTORY_SYNC: std::cell::Cell<bool> =
        const { std::cell::Cell::new(false) };
}

#[cfg(test)]
pub(crate) fn fail_next_record_directory_sync() {
    FAIL_RECORD_DIRECTORY_SYNC.with(|failure| failure.set(true));
}

#[cfg(test)]
fn take_record_directory_sync_failure(name: &str) -> bool {
    name == RECORD_FILE && FAIL_RECORD_DIRECTORY_SYNC.with(|failure| failure.replace(false))
}

/// One private temporary file, `fsync`, `renameat`, then directory `fsync`.
///
/// The directory sync is what makes the new name durable and is required on
/// every write path, including when the directory already existed. A failed
/// step removes the temporary file and never leaves a partial target.
fn write_json(
    directory: &fs::File,
    name: &str,
    raw: &[u8],
    limit: usize,
) -> Result<(), IntentError> {
    if raw.len() > limit {
        return Err(IntentError::InvalidRequest);
    }
    let stamp = std::time::SystemTime::now()
        .duration_since(std::time::UNIX_EPOCH)
        .map_err(|_| IntentError::Io)?
        .as_nanos();
    // Two writes can share a clock tick; the counter makes the temporary name
    // unique within this process so `O_EXCL` never reports a false failure.
    let serial = TEMP_SERIAL.fetch_add(1, std::sync::atomic::Ordering::Relaxed);
    let temp_name = format!("{TEMP_PREFIX}{}-{stamp}-{serial}.tmp", std::process::id());
    let temp = open_at(
        directory,
        OsStr::new(&temp_name),
        libc::O_WRONLY | libc::O_CREAT | libc::O_EXCL | libc::O_NOFOLLOW | libc::O_CLOEXEC,
        0o600,
    )
    .map_err(|_| IntentError::Io)?;
    let result = (|| {
        let metadata = temp.metadata().map_err(|_| IntentError::Io)?;
        if !metadata.is_file()
            || metadata.uid() != unsafe { libc::geteuid() }
            || metadata.mode() & 0o077 != 0
            || metadata.nlink() != 1
            || !acl_is_safe(&temp)
        {
            return Err(IntentError::Unsupported);
        }
        (&temp).write_all(raw).map_err(|_| IntentError::Io)?;
        if unsafe { libc::fchmod(temp.as_raw_fd(), 0o600) } != 0 {
            return Err(IntentError::Io);
        }
        temp.sync_all().map_err(|_| IntentError::Io)?;
        let from = c_name(OsStr::new(&temp_name))?;
        let to = c_name(OsStr::new(name))?;
        if unsafe {
            libc::renameat(
                directory.as_raw_fd(),
                from.as_ptr(),
                directory.as_raw_fd(),
                to.as_ptr(),
            )
        } != 0
        {
            return Err(IntentError::Io);
        }
        #[cfg(test)]
        if take_record_directory_sync_failure(name) {
            return Err(IntentError::Io);
        }
        fsync_directory(directory)
    })();
    if result.is_err() {
        let _ = unlink_at(directory, OsStr::new(&temp_name));
    }
    result
}

fn fsync_directory(directory: &fs::File) -> Result<(), IntentError> {
    if unsafe { libc::fsync(directory.as_raw_fd()) } != 0 {
        return Err(IntentError::Io);
    }
    Ok(())
}

/// Open one private regular file by name under the bound directory, refusing
/// links, extra hard links, foreign owners and group/other modes.
fn open_private_file(
    directory: &fs::File,
    name: &str,
    limit: usize,
) -> Result<Option<(fs::Metadata, fs::File)>, IntentError> {
    let file = match open_at(
        directory,
        OsStr::new(name),
        libc::O_RDONLY | libc::O_NOFOLLOW | libc::O_CLOEXEC | libc::O_NONBLOCK,
        0,
    ) {
        Ok(file) => file,
        Err(error) if error.kind() == io::ErrorKind::NotFound => return Ok(None),
        Err(_) => return Err(IntentError::Unsupported),
    };
    let metadata = file.metadata().map_err(|_| IntentError::Io)?;
    if !metadata.is_file()
        || metadata.uid() != unsafe { libc::geteuid() }
        || metadata.mode() & 0o077 != 0
        || metadata.nlink() != 1
        || metadata.len() > limit as u64
        || !acl_is_safe(&file)
    {
        return Err(IntentError::Unsupported);
    }
    Ok(Some((metadata, file)))
}

fn unlink_at(directory: &fs::File, name: &OsStr) -> io::Result<()> {
    let name = c_name_raw(name)?;
    if unsafe { libc::unlinkat(directory.as_raw_fd(), name.as_ptr(), 0) } != 0 {
        return Err(io::Error::last_os_error());
    }
    Ok(())
}

/// Apple extended-ACL calls. `libc` exposes no `acl_*` bindings, so the
/// read-only subset this module needs is declared here; the declarations match
/// `<sys/acl.h>`.
mod apple_acl {
    use libc::{c_int, c_void};

    pub(super) const ACL_TYPE_EXTENDED: c_int = 0x0000_0100;
    pub(super) const ACL_FIRST_ENTRY: c_int = 0;
    pub(super) const ACL_NEXT_ENTRY: c_int = -1;
    pub(super) const ACL_EXTENDED_ALLOW: c_int = 1;

    /// Directory/regular-file permissions that let another principal add,
    /// replace or remove entries, rewrite metadata or take the object over:
    /// write_data/add_file, delete, append_data/add_subdirectory, delete_child,
    /// write_attributes, write_extattributes, write_security, change_owner.
    pub(super) const ACL_WRITE_MASK: u64 =
        (1 << 2) | (1 << 4) | (1 << 5) | (1 << 6) | (1 << 8) | (1 << 10) | (1 << 12) | (1 << 13);

    pub(super) type Acl = *mut c_void;
    pub(super) type AclEntry = *mut c_void;

    extern "C" {
        pub(super) fn acl_get_fd_np(fd: c_int, kind: c_int) -> Acl;
        pub(super) fn acl_get_entry(acl: Acl, entry_id: c_int, entry: *mut AclEntry) -> c_int;
        pub(super) fn acl_get_tag_type(entry: AclEntry, tag_type: *mut c_int) -> c_int;
        pub(super) fn acl_get_permset_mask_np(entry: AclEntry, mask: *mut u64) -> c_int;
        pub(super) fn acl_free(object: *mut c_void) -> c_int;
        pub(super) fn __error() -> *mut c_int;
    }

    pub(super) fn clear_errno() {
        unsafe {
            *__error() = 0;
        }
    }

    pub(super) fn errno() -> c_int {
        unsafe { *__error() }
    }
}

/// Whether this descriptor has no extended ACL, or only entries that cannot
/// grant another principal write authority.
///
/// A missing ACL is reported as `NULL` with `ENOENT`; any other error means the
/// ACL could not be established, so it fails closed. Allow entries are not
/// qualified by principal: refusing any allow entry with a write bit keeps the
/// check independent of group membership. Deny entries only restrict, and a
/// stock `~/Library` carries a `deny delete` ACL that must not refuse the
/// private state directory.
fn acl_is_safe(file: &fs::File) -> bool {
    apple_acl::clear_errno();
    let acl = unsafe { apple_acl::acl_get_fd_np(file.as_raw_fd(), apple_acl::ACL_TYPE_EXTENDED) };
    if acl.is_null() {
        return apple_acl::errno() == libc::ENOENT;
    }
    struct Handle(apple_acl::Acl);
    impl Drop for Handle {
        fn drop(&mut self) {
            unsafe {
                apple_acl::acl_free(self.0);
            }
        }
    }
    let acl = Handle(acl);
    let mut entry_id = apple_acl::ACL_FIRST_ENTRY;
    loop {
        let mut entry: apple_acl::AclEntry = std::ptr::null_mut();
        apple_acl::clear_errno();
        if unsafe { apple_acl::acl_get_entry(acl.0, entry_id, &mut entry) } != 0 {
            // `acl_get_entry` signals the end of the list with -1 and EINVAL.
            // A failed first entry or any other error leaves the ACL unknown.
            return entry_id == apple_acl::ACL_NEXT_ENTRY && apple_acl::errno() == libc::EINVAL;
        }
        let mut tag = 0;
        let mut mask = 0_u64;
        if unsafe { apple_acl::acl_get_tag_type(entry, &mut tag) } != 0
            || unsafe { apple_acl::acl_get_permset_mask_np(entry, &mut mask) } != 0
        {
            return false;
        }
        if tag == apple_acl::ACL_EXTENDED_ALLOW && mask & apple_acl::ACL_WRITE_MASK != 0 {
            return false;
        }
        entry_id = apple_acl::ACL_NEXT_ENTRY;
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn identity(label: &str) -> AppIdentity {
        AppIdentity::new(
            "XD63JV858G",
            "local.sluice.gui",
            "0.1.30",
            format!("{}-{}", "a".repeat(40), label.repeat(64)),
        )
        .unwrap()
    }

    #[test]
    fn safe_absolute_paths_are_normalized() {
        assert_eq!(
            normalize_path(Path::new("/Applications/Sluice.app")),
            Some(PathBuf::from("/Applications/Sluice.app"))
        );
        for rejected in [
            "relative/Sluice.app",
            "/Applications/../Sluice.app",
            "//Applications/Sluice.app",
            "/Applications//Sluice.app",
            "/",
        ] {
            assert_eq!(normalize_path(Path::new(rejected)), None, "{rejected}");
        }
    }

    #[test]
    fn identity_requires_bounded_tokens() {
        assert!(identity("b").validate());
        assert!(AppIdentity::new("", "local.sluice.gui", "1", "x").is_err());
        assert!(AppIdentity::new("XD63JV858G", "local/modelrouter", "1", "x").is_err());
        assert!(AppIdentity::new("XD63JV858G", "local.sluice.gui", "http://x", "x").is_err());
    }

    #[test]
    fn phases_only_move_forward() {
        // The pending barrier belongs to the exchange owner in both directions,
        // so no public transition reaches it.
        assert!(!Phase::Confirmed.can_advance_to(Phase::ReplacePending));
        assert!(!Phase::ReplacePending.can_advance_to(Phase::Replaced));
        assert!(!Phase::ReplacePending.can_advance_to(Phase::RecoveryRequired));
        assert!(Phase::Confirmed.can_advance_to(Phase::Superseded));
        assert!(Phase::Replaced.can_advance_to(Phase::RestartRequested));
        assert!(!Phase::Confirmed.can_advance_to(Phase::Replaced));
        assert!(!Phase::Replaced.can_advance_to(Phase::Activated));
        assert!(!Phase::Activated.can_advance_to(Phase::Superseded));
    }

    #[test]
    fn backup_locators_must_name_the_staged_app_inside_staging() {
        let staging = Path::new("/private/fixture-staging");
        let locator = BackupLocator::new(staging, staging.join("Sluice.app")).unwrap();
        assert_eq!(locator.staging(), staging);
        assert_eq!(locator.path(), staging.join("Sluice.app"));
        for (staging, staged) in [
            ("/private/staging", "/private/other/Sluice.app"),
            ("/private/staging", "/private/staging"),
            ("/private/staging", "/private/staging/"),
            ("relative/staging", "relative/staging/Sluice.app"),
            ("/private/staging", "/private/staging/../Sluice.app"),
        ] {
            assert_eq!(
                BackupLocator::new(staging, staged),
                Err(IntentError::InvalidRequest),
                "{staging} {staged}"
            );
        }
    }

    #[test]
    fn c_names_reject_components() {
        for name in [".", "..", "a/b", ""] {
            assert!(c_name_raw(OsStr::new(name)).is_err(), "{name}");
        }
        assert!(c_name_raw(OsStr::new(RECORD_FILE)).is_ok());
    }

    #[test]
    fn writes_require_parent_sync_even_if_the_directory_already_exists() {
        use std::os::unix::fs::DirBuilderExt;

        let parent = tempfile::tempdir().unwrap();
        let parent_path = parent.path().canonicalize().unwrap();
        let parent_metadata = parent_path.metadata().unwrap();
        let root = parent_path.join("client-update");
        fs::DirBuilder::new().mode(0o700).create(&root).unwrap();

        let opened = open_private_directory_with(&root, DirectoryUse::Read, |_| {
            panic!("read-only inspection must not sync the parent")
        });
        assert!(opened.unwrap().is_some());

        for mode in [DirectoryUse::Create, DirectoryUse::Write] {
            let result = open_private_directory_with(&root, mode, |file| {
                let metadata = file.metadata().unwrap();
                assert_eq!(metadata.dev(), parent_metadata.dev());
                assert_eq!(metadata.ino(), parent_metadata.ino());
                Err(IntentError::Io)
            });
            assert_eq!(result.unwrap_err(), IntentError::Io);
        }
    }

    #[test]
    fn a_deny_only_acl_does_not_block_private_storage() {
        // `~/Library` carries `group:everyone deny delete` on a stock macOS
        // account. A deny entry only restricts, so it must not be mistaken for
        // a write grant, or every real state directory would fail closed.
        let directory = tempfile::tempdir().unwrap();
        let added = std::process::Command::new("/bin/chmod")
            .args(["+a", "group:everyone deny delete"])
            .arg(directory.path())
            .status();
        if !added.is_ok_and(|status| status.success()) {
            return; // This filesystem has no ACL support; nothing to verify.
        }
        let file = fs::File::open(directory.path()).unwrap();
        assert!(acl_is_safe(&file));
        let _ = std::process::Command::new("/bin/chmod")
            .arg("-N")
            .arg(directory.path())
            .status();
    }
}
