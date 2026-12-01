use serde::{Deserialize, Serialize};

#[derive(Clone, Copy, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum Code {
    SettingsInvalid,
    ConfigUnreadable,
    ConfigInvalid,
    TokenMissing,
    TokenInvalid,
    ConnectFailed,
    Timeout,
    TooLarge,
    RedirectRefused,
    Io,
    Protocol,
    Unsupported,
    RuntimeUnsupported,
    SourceInvalid,
    SourceChanged,
    SignatureInvalid,
    BundleMismatch,
    TeamMismatch,
    ReleaseManifestInvalid,
    AppContractInvalid,
    #[serde(rename = "code_digest_mismatch")]
    ExecutableDigestMismatch,
    BinaryDigestMismatch,
    RuntimeIo,
    RuntimeVersionExists,
    CandidateInvalid,
    InvalidRequest,
    RequestIdConflict,
    RevisionConflict,
    CoreIdentityUnverified,
    CoreIdentityMismatch,
    TransactionBusy,
    CoreStopNotCurrent,
    CoreRunning,
    CoreNotOwned,
    CoreStopUnverified,
    CoreForceEarly,
    CoreForceAlreadyRequested,
    PlatformMigrationConflict,
    PlatformMigrationLocked,
    PlatformMigrationInflight,
    PlatformMigrationIdentity,
    PlatformMigrationStopTimeout,
    PlatformMigrationFailed,
    /// The resident manager predates this App and could not be replaced
    /// because a Core or an operation still depends on it.
    ManagerOutdated,
    OpenRejected,
    OpenUnavailable,
    OpencodeConflict,
    OpencodeUnsupported,
    OpencodeTargetMissing,
    OpencodeSelectionRequired,
    OpencodeRecoveryRequired,
    OpencodeTokenStale,
    ExportBusy,
    ExportCancelled,
    ExportLimit,
    ExportCursorInvalid,
    ExportTargetExists,
    ExportTargetChanged,
    ExportUnavailable,
}

impl std::fmt::Display for Code {
    fn fmt(&self, formatter: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        write!(formatter, "{self:?}")
    }
}
