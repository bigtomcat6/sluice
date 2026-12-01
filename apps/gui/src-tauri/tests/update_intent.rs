#![cfg(target_os = "macos")]

//! Offline fixture tests for the durable client-update intent. Each fixture
//! lives in its own temporary directory; no real App, `/Applications`, user
//! settings, Keychain, manager or Core is read or written. The module is
//! compiled here only and is not registered as a Tauri command.

// The production success path depends on the install module's sealed receipt.
#[path = "../src/update/bundle.rs"]
#[allow(dead_code)]
mod bundle;
#[path = "../src/error.rs"]
#[allow(dead_code)]
mod error;
#[path = "../src/update/extract.rs"]
#[allow(dead_code)]
mod extract;
#[path = "../src/update/github.rs"]
#[allow(dead_code)]
mod github;
#[path = "../src/manager/hash.rs"]
pub(crate) mod hash;
mod manager {
    pub(crate) use crate::hash;
}
#[path = "../src/update/install.rs"]
#[allow(dead_code)]
mod install;
#[path = "../src/update/intent.rs"]
#[allow(dead_code)] // This target exercises the store, not the real install entry.
mod intent;
#[path = "../src/update/prepare.rs"]
#[allow(dead_code)]
mod prepare;
#[path = "../src/update/signature.rs"]
#[allow(dead_code)]
mod signature;
#[path = "../src/update/trusted_key.rs"]
mod trusted_key;

use intent::{
    AppIdentity, BackupLocator, ConfirmRequest, Confirmed, ExecutingApp, GuiCdHash, Inspect,
    IntentError, IntentStore, OwnerOutcome, Phase, ReplaceOutcome, SyncedInstall, LOCK_FILE,
    OWNER_FILE, RECORD_FILE,
};
use serde_json::Value;
use std::{
    fs::{self, OpenOptions},
    os::{
        fd::AsRawFd,
        unix::fs::{symlink, MetadataExt, PermissionsExt},
    },
    path::{Path, PathBuf},
};
use tempfile::TempDir;

const APP_PATH: &str = "/Applications/Sluice.app";
const MOVED_A_PATH: &str = "/Applications/Sluice.app.previous";
const OTHER_PATH: &str = "/Users/example/Downloads/Sluice.app";

fn identity(version: &str, build: char) -> AppIdentity {
    AppIdentity::new(
        "XD63JV858G",
        "local.sluice.gui",
        version,
        format!("{}-{}", "a".repeat(40), build.to_string().repeat(64)),
    )
    .unwrap()
    .with_gui_cdhash(GuiCdHash::from_bytes([build as u8; 20]).unwrap())
}

fn old_app() -> AppIdentity {
    identity("0.1.29", '1')
}

fn target_app() -> AppIdentity {
    identity("0.1.30", '2')
}

fn other_app() -> AppIdentity {
    identity("0.1.28", '3')
}

fn running(path: &str, identity: AppIdentity) -> ExecutingApp {
    ExecutingApp::fixture(path, identity).expect("fixture executing App")
}

struct Fixture {
    _root: TempDir,
    store: IntentStore,
    root: PathBuf,
}

impl Fixture {
    fn new() -> Self {
        let temp = tempfile::tempdir().unwrap();
        // `tempfile` reports `/var/...`, whose `/var` component is a symlink
        // to `/private/var`; the state directory refuses followed components.
        let base = temp.path().canonicalize().unwrap();
        let state = base.join("client-update");
        Self {
            store: IntentStore::new(&state).unwrap(),
            root: state,
            _root: temp,
        }
    }

    fn record_path(&self) -> PathBuf {
        self.root.join(RECORD_FILE)
    }

    fn confirm(&self, operation: &str) -> intent::IntentRecord {
        match self
            .store
            .confirm(ConfirmRequest::new(
                None,
                operation,
                APP_PATH,
                old_app(),
                target_app(),
            ))
            .unwrap()
        {
            Confirmed::Created(record) => record,
            Confirmed::Existing(record) => panic!("unexpected existing record {record:?}"),
        }
    }

    fn backup(&self) -> BackupLocator {
        BackupLocator::new(
            "/private/fixture-staging",
            "/private/fixture-staging/Sluice.app",
        )
        .expect("fixture backup locator")
    }

    /// The durable record, which must already exist.
    fn current(&self) -> intent::IntentRecord {
        match self.store.inspect().unwrap() {
            Inspect::Present(record) => *record,
            other => panic!("expected a durable record, found {other:?}"),
        }
    }

    /// The confirmed record, creating it once if this fixture has none.
    fn confirmed(&self) -> intent::IntentRecord {
        if self.root.join(RECORD_FILE).exists() {
            return self.current();
        }
        self.confirm("op-confirm-0000000001")
    }

    /// Set up a replaced intent without touching an App bundle.
    fn replaced(&self) -> intent::IntentRecord {
        let confirmed = self.confirmed();
        let guard = self
            .store
            .begin_replace(
                confirmed.operation_id(),
                confirmed.revision(),
                self.backup(),
            )
            .expect("fixture replacement guard");
        guard
            .publish(ReplaceOutcome::Installed(SyncedInstall::fixture(
                APP_PATH,
                self.backup(),
            )))
            .expect("fixture applied outcome")
            .record()
            .clone()
    }

    fn restart_requested(&self) -> intent::IntentRecord {
        let replaced = self.replaced();
        self.store
            .advance(replaced.revision(), Phase::RestartRequested)
            .unwrap()
    }

    fn raw(&self) -> Vec<u8> {
        fs::read(self.record_path()).unwrap()
    }
}

#[test]
fn confirm_persists_one_private_record_without_secrets_or_urls() {
    let fixture = Fixture::new();
    let record = fixture.confirm("op-confirm-0000000001");

    assert_eq!(record.revision(), 1);
    assert_eq!(record.phase(), Phase::Confirmed);
    assert_eq!(record.install_path(), Path::new(APP_PATH));
    assert_eq!(record.old(), &old_app());
    assert_eq!(record.target(), &target_app());
    assert_eq!(record.target().team_id(), "XD63JV858G");
    assert_eq!(record.target().bundle_id(), "local.sluice.gui");
    assert_eq!(record.target().version(), "0.1.30");
    assert_eq!(record.target().build_id(), target_app().build_id());

    let directory = fs::metadata(&fixture.root).unwrap();
    assert_eq!(directory.permissions().mode() & 0o777, 0o700);
    assert_eq!(directory.uid(), unsafe { libc::geteuid() });
    let file = fs::metadata(fixture.record_path()).unwrap();
    assert_eq!(file.permissions().mode() & 0o777, 0o600);
    assert_eq!(file.nlink(), 1);

    let value: Value = serde_json::from_slice(&fixture.raw()).unwrap();
    let keys = value
        .as_object()
        .unwrap()
        .keys()
        .cloned()
        .collect::<Vec<_>>();
    assert_eq!(
        keys,
        [
            "install_path",
            "old",
            "operation_id",
            "phase",
            "revision",
            "schema",
            "target"
        ]
    );
    let raw = String::from_utf8(fixture.raw()).unwrap();
    for forbidden in ["http://", "https://", "Bearer", "token", "Authorization"] {
        assert!(!raw.contains(forbidden), "{forbidden} in {raw}");
    }
}

#[test]
fn the_same_exact_target_is_one_logical_update() {
    let fixture = Fixture::new();
    let first = fixture.confirm("op-confirm-0000000001");
    let before = fixture.raw();

    let second = fixture
        .store
        .confirm(ConfirmRequest::new(
            None,
            // A stale UI may propose a new operation id; it must not create a
            // second intent for the same target and path.
            "op-confirm-0000000002",
            APP_PATH,
            old_app(),
            target_app(),
        ))
        .unwrap();
    assert_eq!(second, Confirmed::Existing(first.clone()));
    assert_eq!(fixture.raw(), before);
    assert_eq!(first.operation_id(), "op-confirm-0000000001");

    let entries = fs::read_dir(&fixture.root).unwrap().count();
    assert_eq!(entries, 2, "record and lock only");
}

#[test]
fn an_active_intent_cannot_be_overwritten_by_another_target() {
    let fixture = Fixture::new();
    let first = fixture.confirm("op-confirm-0000000001");
    let before = fixture.raw();

    let result = fixture.store.confirm(ConfirmRequest::new(
        Some(first.revision()),
        "op-confirm-0000000002",
        APP_PATH,
        old_app(),
        other_app(),
    ));
    assert_eq!(result, Err(IntentError::Conflict));
    assert_eq!(fixture.raw(), before);
    assert_eq!(
        fixture.store.inspect().unwrap(),
        Inspect::Present(Box::new(first))
    );
}

#[test]
fn a_terminal_intent_allows_the_next_update_at_the_read_revision() {
    let fixture = Fixture::new();
    fixture.restart_requested();
    let activated = fixture
        .store
        .reconcile(&running(APP_PATH, target_app()))
        .unwrap();
    assert_eq!(activated.outcome(), &intent::ReconcileOutcome::Activated);
    let revision = activated.revision().unwrap();

    // A stale revision cannot replace the completed record.
    assert_eq!(
        fixture.store.confirm(ConfirmRequest::new(
            Some(revision - 1),
            "op-confirm-0000000002",
            APP_PATH,
            target_app(),
            other_app(),
        )),
        Err(IntentError::Conflict)
    );

    // Reusing the completed operation's ID would blur the two logical updates.
    assert_eq!(
        fixture.store.confirm(ConfirmRequest::new(
            Some(revision),
            "op-confirm-0000000001",
            APP_PATH,
            target_app(),
            other_app(),
        )),
        Err(IntentError::Conflict)
    );

    let next = fixture
        .store
        .confirm(ConfirmRequest::new(
            Some(revision),
            "op-confirm-0000000002",
            APP_PATH,
            target_app(),
            other_app(),
        ))
        .unwrap();
    match next {
        Confirmed::Created(record) => {
            assert_eq!(record.revision(), revision + 1);
            assert_eq!(record.phase(), Phase::Confirmed);
            assert_eq!(record.old(), &target_app());
            assert_eq!(record.target(), &other_app());
        }
        Confirmed::Existing(record) => panic!("unexpected existing record {record:?}"),
    }
}

#[test]
fn target_running_from_a_foreign_path_never_confirms_the_restart() {
    let fixture = Fixture::new();
    let restart = fixture.restart_requested();
    let before = fixture.raw();

    let report = fixture
        .store
        .reconcile(&running(OTHER_PATH, target_app()))
        .unwrap();
    assert_eq!(
        report.outcome(),
        &intent::ReconcileOutcome::WrongInstallPath
    );
    assert_eq!(report.revision(), Some(restart.revision()));
    assert_eq!(fixture.raw(), before);
    assert_eq!(
        fixture.store.inspect().unwrap(),
        Inspect::Present(Box::new(restart))
    );

    // The observed image is what the caller reports, not a path this module
    // guesses: the same identity is accepted only when its path also matches.
    let elsewhere = running(OTHER_PATH, target_app());
    assert_eq!(elsewhere.path(), Path::new(OTHER_PATH));
    assert_eq!(elsewhere.identity(), &target_app());
}

#[test]
fn a_different_build_at_the_expected_path_never_confirms_the_restart() {
    let fixture = Fixture::new();
    let restart = fixture.restart_requested();
    let before = fixture.raw();

    // Same install path, same version, different signed build identity.
    let wrong = identity("0.1.30", '4');
    let report = fixture.store.reconcile(&running(APP_PATH, wrong)).unwrap();
    assert_eq!(report.outcome(), &intent::ReconcileOutcome::UnexpectedBuild);
    assert_eq!(report.revision(), Some(restart.revision()));
    assert_eq!(fixture.raw(), before);
    assert_eq!(
        fixture.store.inspect().unwrap(),
        Inspect::Present(Box::new(restart))
    );
}

#[test]
fn the_moved_aside_old_app_still_running_is_not_a_restart() {
    let fixture = Fixture::new();
    let replaced = fixture.replaced();
    let before = fixture.raw();

    // The exchange happened and the user reopened the backup copy of A.
    let report = fixture
        .store
        .reconcile(&running(MOVED_A_PATH, old_app()))
        .unwrap();
    assert_eq!(report.outcome(), &intent::ReconcileOutcome::OldStillRunning);
    assert_eq!(report.revision(), Some(replaced.revision()));
    assert_eq!(fixture.raw(), before);

    // The old App also occupies the install path when the exchange did not
    // happen; that is still not the target.
    let report = fixture
        .store
        .reconcile(&running(APP_PATH, old_app()))
        .unwrap();
    assert_eq!(report.outcome(), &intent::ReconcileOutcome::OldStillRunning);
    assert_eq!(fixture.raw(), before);
}

#[test]
fn the_exact_target_at_the_expected_path_activates_once_across_restart() {
    let fixture = Fixture::new();
    let restart = fixture.restart_requested();

    // A replacement process opens the same private directory and observes the
    // running B. Only this exact identity and path may activate the intent.
    let reopened = IntentStore::new(&fixture.root).unwrap();
    let report = reopened
        .reconcile(&running(APP_PATH, target_app()))
        .unwrap();
    assert_eq!(report.outcome(), &intent::ReconcileOutcome::Activated);
    assert_eq!(report.operation_id(), Some(restart.operation_id()));
    let activated = report.revision().unwrap();
    assert_eq!(activated, restart.revision() + 1);
    let bytes = fixture.raw();

    // The same B starting again reports the same completed operation and does
    // not create another logical update or rewrite the record.
    for _ in 0..2 {
        let report = reopened
            .reconcile(&running(APP_PATH, target_app()))
            .unwrap();
        assert_eq!(
            report.outcome(),
            &intent::ReconcileOutcome::AlreadyActivated
        );
        assert_eq!(report.operation_id(), Some(restart.operation_id()));
        assert_eq!(report.revision(), Some(activated));
    }
    assert_eq!(fixture.raw(), bytes);

    let record = match reopened.inspect().unwrap() {
        Inspect::Present(record) => *record,
        other => panic!("unexpected inspection {other:?}"),
    };
    assert_eq!(record.phase(), Phase::Activated);
    let same = reopened
        .confirm(ConfirmRequest::new(
            None,
            "op-confirm-0000000009",
            APP_PATH,
            old_app(),
            target_app(),
        ))
        .unwrap();
    assert_eq!(same, Confirmed::Existing(record));
}

#[test]
fn a_target_before_any_recorded_replace_is_not_a_restart() {
    let fixture = Fixture::new();
    let confirmed = fixture.confirm("op-confirm-0000000001");
    let before = fixture.raw();

    let report = fixture
        .store
        .reconcile(&running(APP_PATH, target_app()))
        .unwrap();
    assert_eq!(report.outcome(), &intent::ReconcileOutcome::NotYetReplaced);
    assert_eq!(report.revision(), Some(confirmed.revision()));
    assert_eq!(fixture.raw(), before);
}

#[test]
fn a_legacy_or_unpinned_replacement_cannot_activate() {
    let fixture = Fixture::new();
    fixture.restart_requested();
    let pinned: Value = serde_json::from_slice(&fixture.raw()).unwrap();
    for schema in [1, 2] {
        let mut record = pinned.clone();
        record["schema"] = Value::from(schema);
        for side in ["old", "target"] {
            record[side].as_object_mut().unwrap().remove("gui_cdhash");
        }
        let before = serde_json::to_vec(&record).unwrap();
        fs::write(fixture.record_path(), &before).unwrap();
        assert_eq!(
            fixture
                .store
                .reconcile(&running(APP_PATH, target_app()))
                .unwrap()
                .outcome(),
            &intent::ReconcileOutcome::RecoveryRequired
        );
        assert_eq!(fixture.raw(), before);
    }
}

#[test]
fn an_applied_phase_without_its_exchange_owner_cannot_activate() {
    let fixture = Fixture::new();
    let replaced = fixture.replaced();
    fs::remove_file(fixture.root.join(OWNER_FILE)).unwrap();
    let before = fixture.raw();
    let report = fixture
        .store
        .reconcile(&running(APP_PATH, target_app()))
        .unwrap();
    assert_eq!(
        report.outcome(),
        &intent::ReconcileOutcome::RecoveryRequired
    );
    assert_eq!(report.revision(), Some(replaced.revision()));
    assert_eq!(fixture.raw(), before);
}

#[test]
fn a_record_sync_failure_after_rename_cannot_activate_and_keeps_the_locator() {
    let fixture = Fixture::new();
    let confirmed = fixture.confirm("op-confirm-0000000001");
    let guard = fixture
        .store
        .begin_replace(
            confirmed.operation_id(),
            confirmed.revision(),
            fixture.backup(),
        )
        .expect("reserved exchange");

    // The record rename lands, but the directory fsync that would make it
    // durable fails. The visible `replaced` phase must not gain an
    // activation-eligible owner marker.
    intent::fail_next_record_directory_sync();
    assert_eq!(
        guard.publish(ReplaceOutcome::Installed(SyncedInstall::fixture(
            APP_PATH,
            fixture.backup(),
        ))),
        Err(IntentError::Io)
    );
    assert_eq!(fixture.current().phase(), Phase::Replaced);

    // The reserved attempt still names its backup, and its outcome remains
    // pending rather than applied.
    let owner = fixture
        .store
        .outstanding_replace()
        .unwrap()
        .expect("the reserved attempt keeps its backup locator");
    assert_eq!(owner.outcome(), OwnerOutcome::Pending);
    assert_eq!(owner.backup(), &fixture.backup());

    // A fresh store, with the exact target executing at the expected install
    // path, sees the visible replacement but cannot activate it: the owner
    // marker needed for eligibility was never published.
    let before = fixture.raw();
    let next_process = IntentStore::new(fixture.root.as_path()).unwrap();
    let report = next_process
        .reconcile(&running(APP_PATH, target_app()))
        .unwrap();
    assert_eq!(
        report.outcome(),
        &intent::ReconcileOutcome::RecoveryRequired,
        "a visible but unsynced replacement may not activate"
    );
    assert_eq!(report.backup(), Some(&fixture.backup()));
    assert_eq!(fixture.raw(), before);
}

#[test]
fn no_intent_leaves_normal_startup_alone() {
    let fixture = Fixture::new();
    assert_eq!(fixture.store.inspect().unwrap(), Inspect::None);
    let report = fixture
        .store
        .reconcile(&running(APP_PATH, old_app()))
        .unwrap();
    assert_eq!(report.outcome(), &intent::ReconcileOutcome::NoIntent);
    assert_eq!(report.operation_id(), None);
    assert!(
        !fixture.root.exists(),
        "read-only inspection creates nothing"
    );
}

#[test]
fn phase_advance_is_explicit_and_revision_guarded() {
    let fixture = Fixture::new();
    let confirmed = fixture.confirmed();

    // No public advance may enter or leave the pending barrier: it is the
    // exchange owner's phase in both directions.
    assert_eq!(
        fixture.store.advance(confirmed.revision(), Phase::Replaced),
        Err(IntentError::InvalidRequest)
    );
    assert_eq!(
        fixture
            .store
            .advance(confirmed.revision(), Phase::ReplacePending),
        Err(IntentError::InvalidRequest)
    );
    assert_eq!(
        fixture
            .store
            .advance(confirmed.revision(), Phase::Activated),
        Err(IntentError::InvalidRequest)
    );
    assert_eq!(
        fixture
            .store
            .advance(confirmed.revision() + 1, Phase::Superseded),
        Err(IntentError::Conflict)
    );

    // An applied outcome comes only from the exchange owner.
    let replaced = fixture.replaced();
    assert_eq!(replaced.phase(), Phase::Replaced);
    assert_eq!(replaced.revision(), confirmed.revision() + 2);
    assert_eq!(
        fixture.store.advance(replaced.revision(), Phase::Activated),
        Err(IntentError::InvalidRequest)
    );
    // The owner record survives a published outcome: it names the backup of the
    // operation that exchanged.
    let owner = fixture
        .store
        .outstanding_replace()
        .unwrap()
        .expect("the published attempt keeps its backup locator");
    assert_eq!(owner.operation_id(), "op-confirm-0000000001");
    assert_eq!(owner.outcome(), OwnerOutcome::Applied);
    assert_eq!(owner.backup(), &fixture.backup());
}

#[test]
fn only_the_exchange_owner_may_enter_or_leave_the_pending_barrier() {
    let fixture = Fixture::new();
    let confirmed = fixture.confirm("op-confirm-0000000001");
    let before = fixture.raw();

    // No public advance, from either side, can fabricate a replacement.
    for phase in [
        Phase::ReplacePending,
        Phase::Replaced,
        Phase::RecoveryRequired,
        Phase::RestartRequested,
    ] {
        assert_eq!(
            fixture.store.advance(confirmed.revision(), phase),
            Err(IntentError::InvalidRequest),
            "{phase:?}"
        );
    }
    assert_eq!(fixture.raw(), before);

    // Only begin_replace opens the barrier, and it does so under the lock with
    // a durable owner record.
    let guard = fixture
        .store
        .begin_replace(
            confirmed.operation_id(),
            confirmed.revision(),
            fixture.backup(),
        )
        .expect("the confirmed operation may begin one exchange");
    assert_eq!(guard.pending().phase(), Phase::ReplacePending);
    assert_eq!(guard.pending().revision(), confirmed.revision() + 1);
    assert_eq!(guard.backup(), &fixture.backup());
    assert!(fixture.root.join(OWNER_FILE).exists());

    // While the attempt is open, every other writer is refused: the advisory
    // lock is held by the guard and no second exchange may start.
    assert_eq!(
        fixture
            .store
            .advance(guard.pending().revision(), Phase::Replaced),
        Err(IntentError::Busy)
    );
    assert_eq!(
        fixture
            .store
            .begin_replace(
                confirmed.operation_id(),
                confirmed.revision(),
                fixture.backup()
            )
            .err(),
        Some(IntentError::Busy)
    );
    assert_eq!(
        fixture
            .store
            .confirm(ConfirmRequest::new(
                None,
                "op-confirm-0000000002",
                APP_PATH,
                old_app(),
                target_app(),
            ))
            .err(),
        Some(IntentError::Busy)
    );
    assert_eq!(
        fixture.store.reconcile(&running(APP_PATH, old_app())).err(),
        Some(IntentError::Busy)
    );

    // A wrong operation or revision cannot take ownership either, once the
    // guard releases the lock without publishing.
    let pending_revision = guard.pending().revision();
    drop(guard);
    assert_eq!(
        fixture
            .store
            .begin_replace(
                confirmed.operation_id(),
                confirmed.revision(),
                fixture.backup()
            )
            .err(),
        Some(IntentError::Conflict)
    );
    assert_eq!(
        fixture
            .store
            .begin_replace("op-confirm-0000000002", pending_revision, fixture.backup())
            .err(),
        Some(IntentError::Conflict)
    );
}

#[test]
fn an_unpublished_attempt_is_unknown_recovery_with_its_backup_locator() {
    let fixture = Fixture::new();
    let confirmed = fixture.confirm("op-confirm-0000000001");

    // The process reserves the attempt and stops before publishing — a crash
    // during the exchange. Dropping the guard is exactly that state.
    let guard = fixture
        .store
        .begin_replace(
            confirmed.operation_id(),
            confirmed.revision(),
            fixture.backup(),
        )
        .expect("reserved exchange");
    let pending_revision = guard.pending().revision();
    drop(guard);

    assert!(fixture.root.join(OWNER_FILE).exists());
    let owner = fixture
        .store
        .outstanding_replace()
        .unwrap()
        .expect("the reservation is durable");
    assert_eq!(owner.operation_id(), "op-confirm-0000000001");
    assert_eq!(owner.revision(), pending_revision);
    assert_eq!(owner.outcome(), OwnerOutcome::Pending);
    assert_eq!(owner.backup(), &fixture.backup());

    // Reconciliation reports the unknown outcome and the backup location, and
    // never claims the old App is still running or that the target activated.
    for identity in [old_app(), target_app()] {
        let report = fixture
            .store
            .reconcile(&running(APP_PATH, identity.clone()))
            .unwrap();
        assert_eq!(
            report.outcome(),
            &intent::ReconcileOutcome::ReplaceOutcomeUnknown,
            "{identity:?}"
        );
        assert_eq!(report.operation_id(), Some("op-confirm-0000000001"));
        assert_eq!(report.revision(), Some(pending_revision));
        assert_eq!(report.backup(), Some(&fixture.backup()));
    }

    // No retry and no new operation over the unresolved barrier: the same
    // target is not adopted as an "existing" logical update a caller could
    // continue, and no different target may replace it.
    assert_eq!(
        fixture.store.confirm(ConfirmRequest::new(
            None,
            "op-confirm-0000000002",
            APP_PATH,
            old_app(),
            target_app(),
        )),
        Err(IntentError::RecoveryRequired)
    );
    assert_eq!(
        fixture.store.confirm(ConfirmRequest::new(
            Some(pending_revision),
            "op-confirm-0000000003",
            APP_PATH,
            old_app(),
            other_app(),
        )),
        Err(IntentError::Conflict)
    );
    assert_eq!(
        fixture.store.advance(pending_revision, Phase::Replaced),
        Err(IntentError::InvalidRequest),
        "no public advance may leave the barrier"
    );
}

#[test]
fn a_proven_not_applied_attempt_is_distinguished_and_never_retried() {
    let fixture = Fixture::new();
    let confirmed = fixture.confirm("op-confirm-0000000001");
    let guard = fixture
        .store
        .begin_replace(
            confirmed.operation_id(),
            confirmed.revision(),
            fixture.backup(),
        )
        .expect("reserved exchange");
    let pending_revision = guard.pending().revision();
    let published = guard
        .publish(ReplaceOutcome::NotApplied)
        .expect("a proven not-applied exchange is recorded");
    assert_eq!(published.phase(), None);
    assert_eq!(published.record().phase(), Phase::ReplacePending);
    assert_eq!(published.record().revision(), pending_revision);

    // The owner record keeps the proof; the barrier stays because no phase can
    // express it.
    let owner = fixture
        .store
        .outstanding_replace()
        .unwrap()
        .expect("the not-applied reservation is kept");
    assert_eq!(owner.outcome(), OwnerOutcome::NotApplied);
    assert_eq!(
        fixture
            .store
            .reconcile(&running(APP_PATH, target_app()))
            .unwrap()
            .outcome(),
        &intent::ReconcileOutcome::ReplaceNotApplied
    );
    // Even if the target later occupies the install path, the barrier is not a
    // recorded replacement and may not activate.
    assert_eq!(
        fixture
            .store
            .reconcile(&running(APP_PATH, target_app()))
            .unwrap()
            .outcome(),
        &intent::ReconcileOutcome::ReplaceNotApplied
    );

    // A second attempt over the same barrier is refused.
    assert_eq!(
        fixture
            .store
            .begin_replace("op-confirm-0000000001", pending_revision, fixture.backup())
            .err(),
        Some(IntentError::Conflict)
    );
}

#[test]
fn an_uncertain_attempt_publishes_recovery_with_the_backup_locator() {
    let fixture = Fixture::new();
    let confirmed = fixture.confirm("op-confirm-0000000001");
    let guard = fixture
        .store
        .begin_replace(
            confirmed.operation_id(),
            confirmed.revision(),
            fixture.backup(),
        )
        .expect("reserved exchange");
    let published = guard
        .publish(ReplaceOutcome::Uncertain)
        .expect("uncertainty is a recorded recovery case");
    assert_eq!(published.phase(), Some(Phase::RecoveryRequired));
    assert_eq!(published.record().phase(), Phase::RecoveryRequired);
    let owner = fixture
        .store
        .outstanding_replace()
        .unwrap()
        .expect("an uncertain attempt keeps its backup locator");
    assert_eq!(owner.outcome(), OwnerOutcome::Uncertain);
    assert_eq!(owner.backup(), &fixture.backup());

    let revision = published.record().revision();
    assert_eq!(
        fixture.store.advance(revision, Phase::Superseded),
        Err(IntentError::InvalidRequest),
        "a public phase change cannot resolve recovery"
    );
    assert_eq!(
        fixture.store.confirm(ConfirmRequest::new(
            Some(revision),
            "op-confirm-0000000002",
            APP_PATH,
            old_app(),
            other_app(),
        )),
        Err(IntentError::Conflict)
    );
    let recovered = fixture
        .store
        .reconcile(&running(APP_PATH, target_app()))
        .unwrap();
    assert_eq!(
        recovered.outcome(),
        &intent::ReconcileOutcome::RecoveryRequired
    );
    assert_eq!(recovered.backup(), Some(owner.backup()));

    // `begin_replace` cannot be used on a recovery record.
    assert_eq!(
        fixture
            .store
            .begin_replace(
                confirmed.operation_id(),
                published.record().revision(),
                fixture.backup()
            )
            .err(),
        Some(IntentError::Conflict)
    );
}

#[test]
fn a_terminal_phase_cannot_hide_an_unresolved_owner_when_confirming() {
    let fixture = Fixture::new();
    let confirmed = fixture.confirmed();
    let guard = fixture
        .store
        .begin_replace(
            confirmed.operation_id(),
            confirmed.revision(),
            fixture.backup(),
        )
        .unwrap();
    let recovery = guard.publish(ReplaceOutcome::Uncertain).unwrap();

    // A phase written by the previous transition rules must not allow a later
    // confirmation to delete the unresolved backup locator.
    let owner_path = fixture.root.join(OWNER_FILE);
    let owner = fs::read(&owner_path).unwrap();
    let mut record: Value = serde_json::from_slice(&fixture.raw()).unwrap();
    record["phase"] = "superseded".into();
    fs::write(fixture.record_path(), serde_json::to_vec(&record).unwrap()).unwrap();

    assert_eq!(
        fixture.store.confirm(ConfirmRequest::new(
            Some(recovery.record().revision()),
            "op-confirm-0000000002",
            APP_PATH,
            old_app(),
            other_app(),
        )),
        Err(IntentError::RecoveryRequired)
    );
    assert_eq!(fs::read(&owner_path).unwrap(), owner);
}

#[test]
fn a_receipt_for_another_exchange_cannot_publish_replaced() {
    let fixture = Fixture::new();
    let confirmed = fixture.confirmed();
    let guard = fixture
        .store
        .begin_replace(
            confirmed.operation_id(),
            confirmed.revision(),
            fixture.backup(),
        )
        .unwrap();
    let other = BackupLocator::new(
        "/private/other-staging",
        "/private/other-staging/Sluice.app",
    )
    .unwrap();

    assert_eq!(
        guard.publish(ReplaceOutcome::Installed(SyncedInstall::fixture(
            APP_PATH, other
        ))),
        Err(IntentError::Conflict)
    );
    assert_eq!(fixture.current().phase(), Phase::ReplacePending);
    let owner = fixture.store.outstanding_replace().unwrap().unwrap();
    assert_eq!(owner.outcome(), OwnerOutcome::Pending);
    assert_eq!(owner.backup(), &fixture.backup());
}

#[test]
fn an_owner_record_for_another_operation_is_ignored() {
    let fixture = Fixture::new();
    let confirmed = fixture.confirm("op-confirm-0000000001");
    let guard = fixture
        .store
        .begin_replace(
            confirmed.operation_id(),
            confirmed.revision(),
            fixture.backup(),
        )
        .expect("reserved exchange");
    drop(guard);

    // A foreign owner record cannot explain this record: a stale reservation
    // from an older attempt must not be reported as this barrier's attempt.
    let path = fixture.root.join(OWNER_FILE);
    let mut value: Value = serde_json::from_slice(&fs::read(&path).unwrap()).unwrap();
    value["operation_id"] = Value::String("op-confirm-0000000099".into());
    fs::write(&path, serde_json::to_vec(&value).unwrap()).unwrap();
    fs::set_permissions(&path, fs::Permissions::from_mode(0o600)).unwrap();

    let report = fixture
        .store
        .reconcile(&running(APP_PATH, old_app()))
        .unwrap();
    assert_eq!(
        report.outcome(),
        &intent::ReconcileOutcome::ReplaceOutcomeUnknown
    );
    assert_eq!(report.backup(), None);
}

#[test]
fn a_running_unrelated_build_after_activation_is_superseded() {
    let fixture = Fixture::new();
    fixture.restart_requested();
    let report = fixture
        .store
        .reconcile(&running(APP_PATH, target_app()))
        .unwrap();
    assert_eq!(report.outcome(), &intent::ReconcileOutcome::Activated);
    let activated = report.revision().unwrap();

    let report = fixture
        .store
        .reconcile(&running(APP_PATH, other_app()))
        .unwrap();
    assert_eq!(report.outcome(), &intent::ReconcileOutcome::Superseded);
    assert_eq!(report.operation_id(), Some("op-confirm-0000000001"));
    let record = match fixture.store.inspect().unwrap() {
        Inspect::Present(record) => *record,
        other => panic!("unexpected inspection {other:?}"),
    };
    assert_eq!(record.phase(), Phase::Superseded);
    assert_eq!(record.revision(), activated + 1);
}

#[test]
fn corrupt_intent_is_reported_and_never_rewritten_or_reused() {
    let fixture = Fixture::new();
    fixture.confirm("op-confirm-0000000001");
    fs::write(fixture.record_path(), b"{not a record").unwrap();
    fs::set_permissions(fixture.record_path(), fs::Permissions::from_mode(0o600)).unwrap();
    let before = fixture.raw();

    assert_eq!(fixture.store.inspect().unwrap(), Inspect::Corrupt);
    assert_eq!(
        fixture.store.confirm(ConfirmRequest::new(
            None,
            "op-confirm-0000000002",
            APP_PATH,
            old_app(),
            target_app(),
        )),
        Err(IntentError::RecoveryRequired)
    );
    let report = fixture
        .store
        .reconcile(&running(APP_PATH, target_app()))
        .unwrap();
    assert_eq!(
        report.outcome(),
        &intent::ReconcileOutcome::RecoveryRequired
    );
    assert_eq!(report.operation_id(), None);
    assert_eq!(report.revision(), None);
    assert_eq!(fixture.raw(), before);
}

#[test]
fn a_semantically_invalid_record_is_corrupt() {
    let fixture = Fixture::new();
    fixture.confirm("op-confirm-0000000001");
    let good = fixture.raw();

    let mut value: Value = serde_json::from_slice(&good).unwrap();
    value["old"] = value["target"].clone();
    let same = serde_json::to_vec(&value).unwrap();
    fs::write(fixture.record_path(), &same).unwrap();
    fs::set_permissions(fixture.record_path(), fs::Permissions::from_mode(0o600)).unwrap();
    assert_eq!(fixture.store.inspect().unwrap(), Inspect::Corrupt);

    let mut value: Value = serde_json::from_slice(&good).unwrap();
    value["extra"] = Value::Bool(true);
    let extra = serde_json::to_vec(&value).unwrap();
    fs::write(fixture.record_path(), &extra).unwrap();
    fs::set_permissions(fixture.record_path(), fs::Permissions::from_mode(0o600)).unwrap();
    assert_eq!(fixture.store.inspect().unwrap(), Inspect::Corrupt);
    assert_eq!(
        fixture.store.confirm(ConfirmRequest::new(
            None,
            "op-confirm-0000000002",
            APP_PATH,
            old_app(),
            target_app(),
        )),
        Err(IntentError::RecoveryRequired)
    );
}

#[test]
fn unsafe_or_followed_record_files_fail_closed() {
    let fixture = Fixture::new();
    fixture.confirm("op-confirm-0000000001");

    // A symlinked record name is never followed.
    let record = fixture.record_path();
    let outside = fixture.root.parent().unwrap().join("outside.json");
    fs::write(&outside, fixture.raw()).unwrap();
    fs::remove_file(&record).unwrap();
    symlink(&outside, &record).unwrap();
    assert_eq!(fixture.store.inspect().unwrap(), Inspect::Corrupt);
    assert_eq!(
        fixture.store.confirm(ConfirmRequest::new(
            None,
            "op-confirm-0000000002",
            APP_PATH,
            old_app(),
            target_app(),
        )),
        Err(IntentError::RecoveryRequired)
    );
    assert_eq!(fs::read(&outside).unwrap(), fixture.raw());

    // A group/other-readable record is not private and is not trusted.
    let good = fs::read(&outside).unwrap();
    fs::remove_file(&record).unwrap();
    fs::write(&record, &good).unwrap();
    fs::set_permissions(&record, fs::Permissions::from_mode(0o644)).unwrap();
    assert_eq!(fixture.store.inspect().unwrap(), Inspect::Corrupt);
}

#[test]
fn an_unsafe_state_directory_is_refused() {
    let fixture = Fixture::new();
    fixture.confirm("op-confirm-0000000001");
    fs::set_permissions(&fixture.root, fs::Permissions::from_mode(0o755)).unwrap();
    assert_eq!(fixture.store.inspect(), Err(IntentError::Unsupported));

    let outside = tempfile::tempdir().unwrap();
    let link = outside.path().canonicalize().unwrap().join("linked");
    symlink(&fixture.root, &link).unwrap();
    let linked = IntentStore::new(&link).unwrap();
    assert!(!matches!(
        linked.inspect(),
        Ok(Inspect::Present(_)) | Ok(Inspect::None)
    ));
}

#[test]
fn a_held_lock_makes_writers_wait_instead_of_racing() {
    let fixture = Fixture::new();
    let confirmed = fixture.confirm("op-confirm-0000000001");

    let lock = OpenOptions::new()
        .read(true)
        .write(true)
        .open(fixture.root.join(LOCK_FILE))
        .unwrap();
    assert_eq!(
        unsafe { libc::flock(lock.as_raw_fd(), libc::LOCK_EX | libc::LOCK_NB) },
        0
    );

    assert_eq!(
        fixture
            .store
            .begin_replace(
                confirmed.operation_id(),
                confirmed.revision(),
                fixture.backup()
            )
            .err(),
        Some(IntentError::Busy)
    );
    assert_eq!(
        fixture.store.confirm(ConfirmRequest::new(
            None,
            "op-confirm-0000000002",
            APP_PATH,
            old_app(),
            target_app(),
        )),
        Err(IntentError::Busy)
    );
    assert_eq!(unsafe { libc::flock(lock.as_raw_fd(), libc::LOCK_UN) }, 0);

    let guard = fixture
        .store
        .begin_replace(
            confirmed.operation_id(),
            confirmed.revision(),
            fixture.backup(),
        )
        .expect("the released lock admits the exchange owner");
    assert_eq!(guard.pending().phase(), Phase::ReplacePending);
}

#[test]
fn invalid_requests_are_rejected_before_any_write() {
    let fixture = Fixture::new();
    for path in ["relative/Sluice.app", "/Applications/../Sluice.app", "/"] {
        assert_eq!(
            fixture.store.confirm(ConfirmRequest::new(
                None,
                "op-confirm-0000000001",
                path,
                old_app(),
                target_app(),
            )),
            Err(IntentError::InvalidRequest),
            "{path}"
        );
    }
    assert_eq!(
        fixture.store.confirm(ConfirmRequest::new(
            None,
            "short",
            APP_PATH,
            old_app(),
            target_app(),
        )),
        Err(IntentError::InvalidRequest)
    );
    assert_eq!(
        fixture.store.confirm(ConfirmRequest::new(
            None,
            "op-confirm-0000000001",
            APP_PATH,
            old_app(),
            old_app(),
        )),
        Err(IntentError::InvalidRequest)
    );
    assert!(!fixture.root.exists());
}

#[test]
fn install_path_is_stored_in_one_normalized_form() {
    let fixture = Fixture::new();
    match fixture
        .store
        .confirm(ConfirmRequest::new(
            None,
            "op-confirm-0000000001",
            "/Applications/Sluice.app/",
            old_app(),
            target_app(),
        ))
        .unwrap()
    {
        Confirmed::Created(record) => assert_eq!(record.install_path(), Path::new(APP_PATH)),
        Confirmed::Existing(record) => panic!("unexpected existing record {record:?}"),
    }
}

#[test]
fn the_record_contains_only_operation_identity_and_phase() {
    // Guard against accidentally introducing a credential, feed URL, download
    // handle or manager wire field before that interface exists.
    let fixture = Fixture::new();
    let record = fixture.restart_requested();
    let raw = String::from_utf8(fixture.raw()).unwrap();
    assert!(!raw.contains("api.github.com"));
    assert!(!raw.contains("http://"));
    assert!(!raw.contains("https://"));
    assert!(raw.contains(&format!("\"operation_id\":\"{}\"", record.operation_id())));
    assert!(raw.contains("\"phase\":\"restart_requested\""));

    // The durable owner record is paths only: it must never carry a token, a
    // feed URL or a release byte either.
    let owner = String::from_utf8(fs::read(fixture.root.join(OWNER_FILE)).unwrap()).unwrap();
    for forbidden in ["http://", "https://", "Bearer", "token", "Authorization"] {
        assert!(!owner.contains(forbidden), "{forbidden} in {owner}");
    }
    assert!(owner.contains("\"outcome\":\"applied\""));
}

#[test]
fn a_barrier_without_its_owner_record_is_unknown_not_not_applied() {
    let fixture = Fixture::new();
    let confirmed = fixture.confirm("op-confirm-0000000001");
    let guard = fixture
        .store
        .begin_replace(
            confirmed.operation_id(),
            confirmed.revision(),
            fixture.backup(),
        )
        .expect("reserved exchange");
    drop(guard);

    // Simulate a crash between the barrier write and the owner write: the
    // pending record exists, the reservation does not. That is not evidence
    // that the exchange did not happen.
    fs::remove_file(fixture.root.join(OWNER_FILE)).unwrap();
    let report = fixture
        .store
        .reconcile(&running(APP_PATH, old_app()))
        .unwrap();
    assert_eq!(
        report.outcome(),
        &intent::ReconcileOutcome::ReplaceOutcomeUnknown
    );
    assert_eq!(report.backup(), None);
    // Nor may a caller resume it: only a new confirmation path exists, and the
    // barrier still blocks one.
    assert_eq!(
        fixture
            .store
            .begin_replace(
                confirmed.operation_id(),
                confirmed.revision(),
                fixture.backup()
            )
            .err(),
        Some(IntentError::Conflict)
    );
}

#[test]
fn a_corrupt_owner_record_fails_closed() {
    let fixture = Fixture::new();
    let confirmed = fixture.confirm("op-confirm-0000000001");
    let guard = fixture
        .store
        .begin_replace(
            confirmed.operation_id(),
            confirmed.revision(),
            fixture.backup(),
        )
        .expect("reserved exchange");
    drop(guard);

    let path = fixture.root.join(OWNER_FILE);
    fs::write(&path, b"{not an owner").unwrap();
    fs::set_permissions(&path, fs::Permissions::from_mode(0o600)).unwrap();

    assert_eq!(
        fixture.store.outstanding_replace(),
        Err(IntentError::RecoveryRequired)
    );
    assert_eq!(
        fixture.store.reconcile(&running(APP_PATH, old_app())),
        Err(IntentError::RecoveryRequired),
        "a damaged reservation cannot be read as a reconciliation outcome"
    );
    assert_eq!(
        fixture
            .store
            .begin_replace(
                confirmed.operation_id(),
                confirmed.revision(),
                fixture.backup()
            )
            .err(),
        Some(IntentError::Conflict),
        "a barrier whose reservation is damaged still refuses a new attempt"
    );
}
