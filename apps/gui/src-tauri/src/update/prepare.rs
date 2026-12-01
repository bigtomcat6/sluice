//! One verified preparation step between the pinned download and the native
//! install entry.
//!
//! This module is deliberately not declared in `main.rs`: it exposes no Tauri
//! command, IPC, launcher or WebView entry and is compiled only by the
//! dedicated fixture targets. A later slice wires it into `update.rs` and the
//! durable intent record; the one reviewed consumer is
//! `update::install::install_prepared_update`, which consumes
//! [`PreparedUpdate`] directly.
//!
//! Input is exactly the [`DownloadedUpdate`] produced by `update::github`: the
//! opaque `ReleaseTarget`, the unlinked read-only archive descriptor and the
//! `.sig` bytes. The chain fails closed at every boundary:
//!
//! 1. The production entry loads the one pinned updater key from
//!    `update::trusted_key`. An empty pin never reaches an extractor.
//! 2. `TrustedKey::verify_archive` binds the signed trusted comment to the
//!    target's canonical `0.1.x` version and archive name, and returns the
//!    same descriptor that was hashed.
//! 3. `extract_verified_app` writes the authenticated stream into a fresh
//!    private staging directory that the returned value owns.
//! 4. `verify_staged_app` binds the staged bundle's version, commit and Team to
//!    the same target. The verified path must still name the extraction-bound
//!    App, whose whole tree must match the authenticated archive.
//!
//! [`PreparedUpdate`] owns the staging tree and the verified App token, plus
//! the authenticated facts the next installer needs: the raw signed Core
//! digest, its build id and the sealed bundle build. It performs no swap,
//! relaunch, manager request or UI change; dropping it removes an uninstalled
//! staging tree.

#![cfg(target_os = "macos")]

use super::{
    bundle::{self, BundleError, ExpectedBundle, Runner, VerifiedApp},
    extract::{self, ExtractError, StagedApp},
    github::{DownloadedUpdate, ReleaseTarget},
    signature::{ExpectedArchive, SignatureError, TrustedKey},
    trusted_key,
};
use crate::error::Code;
use std::{error::Error, fmt, path::Path};

/// A fixed, non-sensitive preparation failure. No path, key, signature or
/// release bytes enter this type.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub(crate) enum PrepareError {
    /// The checked-in updater public key is empty: no release can be prepared.
    PinUnavailable,
    /// The archive did not verify against the pinned key and target identity.
    Signature(SignatureError),
    /// The authenticated stream could not be extracted into private staging.
    Extract(ExtractError),
    /// The staged bundle did not pass Apple or target identity verification.
    Bundle(BundleError),
}

impl PrepareError {
    pub(crate) fn code(self) -> Code {
        match self {
            Self::PinUnavailable => Code::SignatureInvalid,
            Self::Signature(error) => error.code(),
            Self::Extract(error) => error.code(),
            Self::Bundle(error) => error.code(),
        }
    }
}

impl fmt::Display for PrepareError {
    fn fmt(&self, formatter: &mut fmt::Formatter<'_>) -> fmt::Result {
        match self {
            Self::PinUnavailable => {
                write!(
                    formatter,
                    "{}: updater public key is not configured",
                    self.code()
                )
            }
            Self::Signature(error) => error.fmt(formatter),
            Self::Extract(error) => error.fmt(formatter),
            Self::Bundle(error) => error.fmt(formatter),
        }
    }
}

impl Error for PrepareError {
    fn source(&self) -> Option<&(dyn Error + 'static)> {
        match self {
            Self::PinUnavailable => None,
            Self::Signature(error) => Some(error),
            Self::Extract(error) => Some(error),
            Self::Bundle(error) => Some(error),
        }
    }
}

/// The only successful preparation result.
///
/// Fields are private and the only constructors are the verified entries
/// below, so a caller cannot assemble incomplete release or App facts. The
/// staging owner comes first so dropping the value removes the candidate
/// before the verified path token is released.
pub(crate) struct PreparedUpdate {
    staging: StagedApp,
    staging_node: (u64, u64),
    app: VerifiedApp,
    target: ReleaseTarget,
}

impl PreparedUpdate {
    /// The immutable release tuple the downloaded archive was pinned to.
    pub(crate) fn target(&self) -> &ReleaseTarget {
        &self.target
    }

    /// The private staging tree extracted from the authenticated archive.
    pub(crate) fn staged(&self) -> &StagedApp {
        &self.staging
    }

    /// Device and inode measured from the extraction's staging descriptor.
    pub(crate) fn staging_node(&self) -> (u64, u64) {
        self.staging_node
    }

    /// The verified App inside [`Self::staged`].
    pub(crate) fn verified_app(&self) -> &VerifiedApp {
        &self.app
    }

    /// The exact signed `Contents/MacOS/router` bytes digest measured on the
    /// staged tree, not a pre-sign manifest value.
    pub(crate) fn core_binary_sha256(&self) -> &str {
        self.app.bound().core().binary_sha256()
    }

    /// The verified Core build id: release commit plus the raw signed digest.
    pub(crate) fn core_build_id(&self) -> &str {
        self.app.bound().core().build_id()
    }

    /// The sealed `CFBundleVersion` of the staged App.
    pub(crate) fn bundle_build(&self) -> &str {
        self.app.bound().bundle_build()
    }

    /// Consume the result for the atomic exchange. The caller then owns the
    /// staging tree and must keep it as the old-App backup after a successful
    /// swap; dropping it early removes that backup. The reviewed install entry
    /// disarms [`StagedApp`] cleanup immediately before
    /// the syscall.
    pub(crate) fn into_parts(self) -> (StagedApp, VerifiedApp, ReleaseTarget) {
        (self.staging, self.app, self.target)
    }
}

/// Verify, extract and stage one downloaded update with the production pin.
///
/// This is the production-facing entry. The checked-in key file is the only
/// source of trust; an empty file fails before the archive is read. The caller
/// must pass a private staging parent on the install volume and must then use
/// [`PreparedUpdate`] only for the verified exchange. No swap, relaunch,
/// manager call or UI change happens here.
pub(crate) fn prepare_downloaded_update(
    downloaded: DownloadedUpdate,
    staging_parent: &Path,
) -> Result<PreparedUpdate, PrepareError> {
    let encoded = trusted_key::updater_public_key();
    if encoded.trim().is_empty() {
        return Err(PrepareError::PinUnavailable);
    }
    let trusted = TrustedKey::from_base64(encoded).map_err(PrepareError::Signature)?;
    prepare_with(downloaded, staging_parent, &trusted, None)
}

/// Fixture seam: the same preparation chain with an explicit throwaway key and
/// an injected OS verification runner, so tests never sign, notarize or launch
/// a real App. Production reaches [`bundle::verify_staged_app`] below.
#[cfg(test)]
pub(crate) fn prepare_downloaded_update_with(
    downloaded: DownloadedUpdate,
    staging_parent: &Path,
    trusted: &TrustedKey,
    runner: &dyn Runner,
) -> Result<PreparedUpdate, PrepareError> {
    prepare_with(downloaded, staging_parent, trusted, Some(runner))
}

fn prepare_with(
    downloaded: DownloadedUpdate,
    staging_parent: &Path,
    trusted: &TrustedKey,
    runner: Option<&dyn Runner>,
) -> Result<PreparedUpdate, PrepareError> {
    let (target, archive, signature) = downloaded.into_parts();
    let version = target.version().to_string();
    let expected_archive =
        ExpectedArchive::new(&version, target.archive().name()).map_err(PrepareError::Signature)?;
    // Validate every release expectation before any archive byte reaches the
    // extractor, so incomplete target facts cannot leave a staging tree.
    let expected_bundle = ExpectedBundle::new(&version, target.commit(), target.team_id())
        .map_err(PrepareError::Bundle)?;
    let archive = trusted
        .verify_archive(archive, &signature, &expected_archive)
        .map_err(PrepareError::Signature)?;
    let staged =
        extract::extract_verified_app(archive, staging_parent).map_err(PrepareError::Extract)?;
    let staging_node = staged.staging_node().map_err(PrepareError::Extract)?;
    let app_node = staged.app_node().map_err(PrepareError::Extract)?;

    let app = match runner {
        Some(runner) => {
            bundle::verify_staged_app_with_runner(staged.bundle_path(), &expected_bundle, runner)
        }
        None => bundle::verify_staged_app(staged.bundle_path(), &expected_bundle),
    }
    .map_err(PrepareError::Bundle)?;

    if app.app_node() != app_node {
        return Err(PrepareError::Bundle(BundleError::new(
            Code::BundleMismatch,
            "verified App directory does not match the extracted App",
        )));
    }
    staged.verify_tree().map_err(PrepareError::Extract)?;
    Ok(PreparedUpdate {
        staging: staged,
        staging_node,
        app,
        target,
    })
}
