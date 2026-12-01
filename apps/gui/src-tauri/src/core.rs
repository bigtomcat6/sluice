use crate::{
    error::Code,
    manager::{
        ManagerAction, ManagerClient, ManagerError, ManagerPaths, ManagerSnapshot, ManagerStatus,
        OperationId, Reply, Request, Revision, Runtime,
    },
    settings::{CoreOwnership, RouterSource, Settings, SettingsStore},
};
use serde::Serialize;
use std::{
    fs,
    io::{Read, Seek, SeekFrom},
    path::{Path, PathBuf},
    sync::{
        atomic::{AtomicBool, Ordering},
        Arc, Mutex,
    },
    time::{Duration, Instant, SystemTime, UNIX_EPOCH},
};
use tauri::{Emitter, Manager};
pub mod binary;
pub mod bootstrap;
pub mod tools;

/// The only C8 receipt that proves the source instance was actually stopped
/// (a completed restart receipt is not a stop and may have started another).
pub(crate) const STOP_RECEIPT: &str = "core_stop_requested";

/// The bounded wait for that one accepted C8 stop receipt.
pub(crate) const STOP_RECEIPT_BUDGET: Duration = Duration::from_secs(40);

/// The whole blocking quit decision shared by the Tauri command and its tests.
/// `Ok` is the only exit authorization: either a same-ID completed C8 stop
/// receipt was observed, or the quit observation positively reported no running
/// Core and no manual stop. Every timeout, non-completed receipt or unknown
/// authority is a typed error, so no caller can exit on an unproven stop.
pub(crate) fn quit_authorization(
    store: &SettingsStore,
    core: &CoreManager,
) -> Result<CommandOutcome, ManagerError> {
    quit_authorization_within(store, core, STOP_RECEIPT_BUDGET)
}

fn quit_authorization_within(
    store: &SettingsStore,
    core: &CoreManager,
    budget: Duration,
) -> Result<CommandOutcome, ManagerError> {
    let captured = store.quit_core_paths().map_err(ManagerError::from)?;
    if let Some(outcome) = crate::services::quit_blocking_within(store, core, &captured, budget)? {
        return Ok(outcome);
    }
    // Nothing is running on the checked observation: exit without inventing a
    // stop receipt. Any unknown authority already failed above.
    let status = core.quit_status()?;
    // The final observation is authoritative too: if a Core, an uncertain
    // external instance or a manual stop appeared after the checked absence,
    // that absence no longer holds. Never authorize an exit that could leave a
    // live Core behind, and do not start a stop/recovery/force from here.
    if status.protected_running() {
        return Err(ManagerError {
            code: Code::TransactionBusy,
            current_status: Some(Box::new(status)),
            request_id: None,
            frozen_reply: None,
        });
    }
    Ok(CommandOutcome {
        operation_id: OperationId::random()?,
        state: "completed".into(),
        result_code: None,
        status,
    })
}

#[cfg(test)]
pub(crate) fn quit_authorization_for_test(
    store: &SettingsStore,
    core: &CoreManager,
    budget: Duration,
) -> Result<CommandOutcome, ManagerError> {
    quit_authorization_within(store, core, budget)
}

#[derive(Clone, Debug, Serialize, PartialEq, Eq)]
pub struct CoreState {
    pub revision: String,
    pub connected: bool,
    pub kind: String,
    pub elapsed_ms: u64,
    pub stop_elapsed_ms: u64,
    pub code: Option<i32>,
    pub signal: Option<i32>,
    pub quit_requested: bool,
    pub quit_confirmed: bool,
    pub owned_pid: Option<u32>,
}

impl CoreState {
    fn unknown(revision: String) -> Self {
        Self {
            revision,
            connected: false,
            kind: "unknown".into(),
            elapsed_ms: 0,
            stop_elapsed_ms: 0,
            code: None,
            signal: None,
            quit_requested: false,
            quit_confirmed: false,
            owned_pid: None,
        }
    }
}

#[derive(Clone, Debug, Serialize)]
pub struct CommandOutcome {
    pub operation_id: OperationId,
    pub state: String,
    pub result_code: Option<String>,
    pub status: ManagerStatus,
}

impl CommandOutcome {
    pub fn completed(&self) -> bool {
        self.state == "completed"
    }

    /// A failed, aborted or timed-out receipt is a failure to the caller. It is
    /// never projected as a completed restart/stop merely because the wait
    /// itself returned.
    pub fn into_error(self) -> ManagerError {
        let code = match self.result_code.as_deref() {
            Some("timeout") | Some("core_restart_timeout") | Some("core_stop_timeout") => {
                Code::Timeout
            }
            Some(value) => crate::manager::code_from_manager(value),
            None => Code::Io,
        };
        ManagerError {
            code,
            current_status: Some(Box::new(self.status)),
            request_id: Some(self.operation_id),
            frozen_reply: None,
        }
    }
}

#[derive(Clone, PartialEq, Eq)]
struct ObservationBinding {
    revision: Revision,
    manager_build: crate::manager::Build,
    core: crate::manager::CoreStatus,
    target: Option<crate::manager::LaunchTarget>,
    force: Option<(
        OperationId,
        crate::manager::Identity,
        crate::manager::ForceAvailability,
    )>,
}
impl From<&ManagerStatus> for ObservationBinding {
    fn from(status: &ManagerStatus) -> Self {
        Self {
            revision: status.revision.clone(),
            manager_build: status.manager_build.clone(),
            core: status.core.clone(),
            target: status.launch_target.clone(),
            force: status.manual_stop.as_ref().map(|stop| {
                (
                    stop.operation_id.clone(),
                    stop.core.clone(),
                    stop.force.clone(),
                )
            }),
        }
    }
}
struct CachedContract {
    proof: crate::manager::ContractProof,
    binding: ObservationBinding,
    expires: Instant,
    generation: u64,
}
struct NativePublication {
    epoch: String,
    sequence: u64,
    generation: u64,
    binding: Option<ObservationBinding>,
    proof: Option<CachedContract>,
    latest: Option<ManagerSnapshot>,
}
impl NativePublication {
    fn new() -> Self {
        Self {
            epoch: OperationId::random()
                .map(|id| id.to_string())
                .unwrap_or_default(),
            sequence: 0,
            generation: 0,
            binding: None,
            proof: None,
            latest: None,
        }
    }
    fn observe(&mut self, next: Option<ObservationBinding>) {
        // The first equal diagnostic may arrive while the first proof runs.
        // Only an actual change/disconnection invalidates its generation.
        if next.is_none()
            || self
                .binding
                .as_ref()
                .is_some_and(|old| Some(old) != next.as_ref())
        {
            self.generation = self.generation.saturating_add(1);
            self.proof = None;
        }
        self.binding = next;
    }
}

/// GUI-side compatibility projection over the one manager authority. It owns no
/// child process, no signal path and no local lifecycle retry.
pub struct CoreManager {
    runtime: Option<Runtime>,
    publication: Mutex<NativePublication>,
    proof_admission: Arc<tokio::sync::Semaphore>,
    client: ManagerClient,
    paths: Option<ManagerPaths>,
    cache: Mutex<Option<ManagerStatus>>,
    last_error: Mutex<Option<Code>>,
    quit_confirmed: AtomicBool,
    legacy: bool,
}

impl CoreManager {
    pub fn from_runtime(runtime: Runtime) -> Self {
        Self {
            client: runtime.client(),
            paths: Some(runtime.paths.clone()),
            runtime: Some(runtime),
            publication: Mutex::new(NativePublication::new()),
            proof_admission: Arc::new(tokio::sync::Semaphore::new(1)),
            cache: Mutex::new(None),
            last_error: Mutex::new(None),
            quit_confirmed: AtomicBool::new(false),
            legacy: false,
        }
    }

    /// Establish production authority once at GUI startup. It negotiates the
    /// manager hello and observes the current journal; it never forces, cancels
    /// or starts a Core. In test isolation it never spawns a manager.
    pub fn startup(&self) -> Result<(), ManagerError> {
        let Some(_runtime) = self.runtime.as_ref() else {
            return Ok(());
        };
        let established: Result<(), ManagerError> = (|| {
            if std::env::var("ROUTER_TEST_INSTANCE").as_deref() == Ok("1") {
                self.hello()?;
                let status = self.observe_status()?;
                self.remember(&status);
            } else {
                self.startup_recovering()?;
            }
            Ok(())
        })();
        if let Err(error) = &established {
            self.remember_error(error.code);
        }
        established
    }

    /// The one production recovery path: one ensure_started and one direct
    /// status observation. It never calls `status()` again, so startup cannot
    /// trigger a second recovery.
    fn startup_recovering(&self) -> Result<(), ManagerError> {
        if self.legacy {
            return Ok(());
        }
        self.require_runtime()
            .map_err(ManagerError::from)?
            .ensure_started()?;
        let status = self.observe_status()?;
        self.remember(&status);
        Ok(())
    }

    #[cfg(test)]
    pub(crate) fn startup_recovering_for_test(&self) -> Result<(), ManagerError> {
        self.startup_recovering()
    }

    /// Legacy/test construction without a manager authority. Production uses
    /// `from_runtime`; this path can still read local logs but cannot launch a
    /// Core or signal any process.
    #[cfg(test)]
    pub fn new(log_dir: PathBuf) -> Self {
        let socket = log_dir
            .parent()
            .map(|parent| parent.join("manager.sock"))
            .unwrap_or_else(|| log_dir.join("manager.sock"));
        Self {
            runtime: None,
            client: ManagerClient::new(socket),
            paths: None,
            publication: Mutex::new(NativePublication::new()),
            proof_admission: Arc::new(tokio::sync::Semaphore::new(1)),
            cache: Mutex::new(None),
            last_error: Mutex::new(None),
            quit_confirmed: AtomicBool::new(false),
            legacy: true,
        }
    }

    #[cfg(test)]
    pub(crate) fn with_client(client: ManagerClient) -> Self {
        Self {
            runtime: None,
            client,
            paths: None,
            publication: Mutex::new(NativePublication::new()),
            proof_admission: Arc::new(tokio::sync::Semaphore::new(1)),
            cache: Mutex::new(None),
            last_error: Mutex::new(None),
            quit_confirmed: AtomicBool::new(false),
            legacy: false,
        }
    }

    fn require_runtime(&self) -> Result<&Runtime, Code> {
        self.runtime.as_ref().ok_or(Code::Unsupported)
    }

    fn cached(&self) -> Option<ManagerStatus> {
        self.cache.lock().ok().and_then(|value| value.clone())
    }

    fn remember(&self, status: &ManagerStatus) {
        if let Ok(mut publication) = self.publication.lock() {
            publication.observe(Some(ObservationBinding::from(status)));
        }
        if let Ok(mut cache) = self.cache.lock() {
            *cache = Some(status.clone());
        }
        if let Ok(mut error) = self.last_error.lock() {
            *error = None;
        }
    }

    fn remember_error(&self, code: Code) {
        if let Ok(mut publication) = self.publication.lock() {
            publication.observe(None);
        }
        if let Ok(mut error) = self.last_error.lock() {
            *error = Some(code);
        }
    }

    pub fn hello(&self) -> Result<crate::manager::HelloResult, ManagerError> {
        let reply = self.client.call(&Request::hello(OperationId::random()?))?;
        match reply.result {
            Some(crate::manager::ReplyResult::Hello(value)) => {
                value.validate()?;
                if value.manager_ipc.major != 1 {
                    return Err(Code::Unsupported.into());
                }
                Ok(value)
            }
            _ => Err(Code::Protocol.into()),
        }
    }

    /// Re-establish manager authority for non-force work. A manager that
    /// exited or crashed while the GUI stayed open is recovered through the
    /// same verified bootstrap seam, which reconciles its durable journal. The
    /// force path deliberately never calls this helper.
    fn recover_authority(&self) -> Result<(), ManagerError> {
        if self.legacy {
            return Ok(());
        }
        let Some(runtime) = self.runtime.as_ref() else {
            return Ok(());
        };
        if std::env::var("ROUTER_TEST_INSTANCE").as_deref() == Ok("1") {
            self.hello().map(|_| ())
        } else {
            runtime.ensure_started().map(|_| ())
        }
    }

    pub fn status(&self) -> Result<ManagerStatus, ManagerError> {
        self.observe_status()
    }

    /// Recovery belongs only to an explicit operation, never to observations.
    pub(crate) fn recover_then_observe(&self) -> Result<ManagerStatus, ManagerError> {
        self.recover_authority()?;
        self.observe_status()
    }

    /// Pure IPC reads for proof never remember intermediate success/failure.
    pub fn observe_status_until(&self, deadline: Instant) -> Result<ManagerStatus, ManagerError> {
        crate::services::before_deadline(deadline)?;
        let reply = self.client.status_until(OperationId::random()?, deadline)?;
        let status = match reply.result {
            Some(crate::manager::ReplyResult::Status(value)) => value.status,
            _ => return Err(Code::Protocol.into()),
        };
        status.validate()?;
        crate::services::before_deadline(deadline)?;
        Ok(status)
    }

    fn observe_status(&self) -> Result<ManagerStatus, ManagerError> {
        let observed = self.observe_status_until(Instant::now() + Duration::from_secs(3));
        match &observed {
            Ok(status) => self.remember(status),
            Err(error) => self.remember_error(error.code),
        }
        observed
    }

    /// The only completion-baseline read for a registration: exactly the
    /// expected revision, or a typed conflict carrying the real current status.
    /// The caller's expected revision is never replaced.
    pub fn status_at_revision(&self, expected: &Revision) -> Result<ManagerStatus, ManagerError> {
        let status = self.status()?;
        Self::revisioned(status, expected)
    }

    /// Quit-owned completion baseline: one direct observation, no authority
    /// recovery, and the exact expected revision or a typed conflict.
    pub(crate) fn quit_status_at_revision(
        &self,
        expected: &Revision,
    ) -> Result<ManagerStatus, ManagerError> {
        let status = self.observe_status()?;
        Self::revisioned(status, expected)
    }

    fn revisioned(
        status: ManagerStatus,
        expected: &Revision,
    ) -> Result<ManagerStatus, ManagerError> {
        if &status.revision != expected {
            return Err(ManagerError {
                code: Code::RevisionConflict,
                current_status: Some(Box::new(status)),
                request_id: None,
                frozen_reply: None,
            });
        }
        Ok(status)
    }

    pub fn state(&self) -> Result<CoreState, ManagerError> {
        let status = self.status()?;
        Ok(self.project(&status))
    }

    /// Independent diagnostic heartbeat: no admission gate, HTTP or recovery.
    pub fn manager_snapshot(&self) -> ManagerSnapshot {
        self.publish_observation(
            self.observe_status_until(Instant::now() + Duration::from_secs(3)),
            None,
            false,
            None,
        )
    }

    fn publish_observation(
        &self,
        observed: Result<ManagerStatus, ManagerError>,
        acquired: Option<(crate::manager::ContractProof, Instant, u64)>,
        proof_failed: bool,
        context: Option<(Instant, u64)>,
    ) -> ManagerSnapshot {
        let mut publication = self
            .publication
            .lock()
            .unwrap_or_else(|error| error.into_inner());
        if let Some((deadline, generation)) = &context {
            let binding = observed.as_ref().ok().map(ObservationBinding::from);
            if Instant::now() >= *deadline
                || publication.generation != *generation
                || (acquired.is_some()
                    && publication
                        .binding
                        .as_ref()
                        .is_some_and(|current| Some(current) != binding.as_ref()))
            {
                return self.unpublished(&publication);
            }
        }
        let binding = observed.as_ref().ok().map(ObservationBinding::from);
        publication.observe(binding.clone());
        if proof_failed {
            publication.proof = None;
            publication.generation = publication.generation.saturating_add(1);
        }
        let (connected, status, code) = match observed {
            Ok(status) => {
                if let Ok(mut cache) = self.cache.lock() {
                    *cache = Some(status.clone());
                }
                if let Ok(mut error) = self.last_error.lock() {
                    *error = None;
                }
                (true, Some(status), None)
            }
            Err(error) => {
                if let Ok(mut last) = self.last_error.lock() {
                    *last = Some(error.code);
                }
                (false, self.cached(), Some(error.code))
            }
        };
        if let Some((proof, expires, generation)) = acquired {
            if let Some(binding) = binding {
                if Instant::now() < expires && publication.generation == generation {
                    publication.proof = Some(CachedContract {
                        proof,
                        binding,
                        expires,
                        generation,
                    });
                }
            }
        }
        if publication.proof.as_ref().is_some_and(|cached| {
            Instant::now() >= cached.expires
                || Some(&cached.binding) != publication.binding.as_ref()
                || cached.generation != publication.generation
        }) {
            publication.proof = None;
        }
        let mut core = status
            .as_ref()
            .map(|status| self.project(status))
            .unwrap_or_else(|| CoreState::unknown("0".into()));
        if !connected {
            core.connected = false;
            core.kind = "unknown".into();
        }
        let sequence = publication.sequence.checked_add(1);
        if sequence.is_none() {
            publication.proof = None;
            core.connected = false;
            core.kind = "unknown".into();
        }
        publication.sequence = sequence.unwrap_or(u64::MAX);
        let snapshot = ManagerSnapshot {
            connected: connected && sequence.is_some(),
            status,
            core,
            code: if sequence.is_some() {
                code
            } else {
                Some(Code::Protocol)
            },
            native_seam: crate::manager::NativeSeam {
                version: 1,
                epoch: publication.epoch.clone(),
                sequence: publication.sequence.to_string(),
                compatibility: publication
                    .proof
                    .as_ref()
                    .map(|cached| cached.proof.clone()),
            },
        };
        publication.latest = Some(snapshot.clone());
        snapshot
    }

    /// A stale worker cannot take a new publication sequence or replace newer
    /// diagnostics. The latest wrapper may predate an ordinary status failure
    /// or binding change, so its retained status is always display-only here.
    fn unpublished(&self, publication: &NativePublication) -> ManagerSnapshot {
        if let Some(mut snapshot) = publication.latest.clone() {
            snapshot.connected = false;
            snapshot.core.connected = false;
            snapshot.core.kind = "unknown".into();
            snapshot.native_seam.compatibility = None;
            return snapshot;
        }
        ManagerSnapshot {
            connected: false,
            status: None,
            core: CoreState::unknown("0".into()),
            code: Some(Code::Timeout),
            native_seam: crate::manager::NativeSeam {
                version: 1,
                epoch: publication.epoch.clone(),
                sequence: publication.sequence.to_string(),
                compatibility: None,
            },
        }
    }

    pub async fn proof_snapshot(
        self: &Arc<Self>,
        store: Arc<SettingsStore>,
        deadline: Instant,
    ) -> ManagerSnapshot {
        // try_acquire_owned never waits and its permit lives in the worker even
        // if timeout drops this JoinHandle while a local OS operation is stuck.
        let Ok(permit) = self.proof_admission.clone().try_acquire_owned() else {
            return self.publish_observation(Err(Code::TransactionBusy.into()), None, true, None);
        };
        let core = self.clone();
        self.bounded_proof_worker(deadline, permit, move || {
            let generation = core
                .publication
                .lock()
                .map_err(|_| Code::Io)
                .ok()?
                .generation;
            let verified = (|| {
                let first = core.observe_status_until(deadline)?;
                let registered =
                    crate::services::capture_contract_target(&store, &first, deadline)?;
                let lifecycle = tauri::async_runtime::block_on(crate::control::lifecycle_get(
                    &registered,
                    deadline,
                ))?;
                crate::services::before_deadline(deadline)?;
                if first.core.identity.as_ref() != Some(&lifecycle.identity)
                    || first.core.build.as_ref() != Some(&lifecycle.build)
                {
                    return Err(ManagerError::from(Code::CoreIdentityMismatch));
                }
                let after = crate::services::capture_contract_target(&store, &first, deadline)?;
                if !registered.same(&after)? {
                    return Err(Code::CoreIdentityMismatch.into());
                }
                let second = core.observe_status_until(deadline)?;
                if ObservationBinding::from(&first) != ObservationBinding::from(&second) {
                    return Err(Code::RevisionConflict.into());
                }
                crate::services::before_deadline(deadline)?;
                let proof = crate::manager::ContractProof {
                    kind: "verified_contract".into(),
                    identity: lifecycle.identity,
                    build: crate::manager::ContractBuild {
                        version: lifecycle.build.version,
                        commit: lifecycle.build.commit,
                    },
                    control_contract: lifecycle.control_contract,
                };
                Ok((second, proof))
            })();
            if crate::services::before_deadline(deadline).is_err() {
                return None;
            }
            match verified {
                Ok((status, proof)) => Some(core.publish_observation(
                    Ok(status),
                    Some((proof, deadline, generation)),
                    false,
                    Some((deadline, generation)),
                )),
                Err(_) => {
                    let observed = core.observe_status_until(deadline);
                    if crate::services::before_deadline(deadline).is_err() {
                        return None;
                    }
                    Some(core.publish_observation(
                        observed,
                        None,
                        true,
                        Some((deadline, generation)),
                    ))
                }
            }
        })
        .await
    }

    async fn bounded_proof_worker(
        self: &Arc<Self>,
        deadline: Instant,
        permit: tokio::sync::OwnedSemaphorePermit,
        work: impl FnOnce() -> Option<ManagerSnapshot> + Send + 'static,
    ) -> ManagerSnapshot {
        let task = tauri::async_runtime::spawn_blocking(move || {
            let _permit = permit;
            if crate::services::before_deadline(deadline).is_err() {
                return None;
            }
            work()
        });
        match tokio::time::timeout_at(tokio::time::Instant::from_std(deadline), task).await {
            Ok(Ok(Some(snapshot))) if Instant::now() < deadline => snapshot,
            _ => self.publish_observation(Err(Code::Timeout.into()), None, true, None),
        }
    }

    pub(crate) fn project(&self, status: &ManagerStatus) -> CoreState {
        let stopped = status.recent_commands.iter().any(|receipt| {
            receipt.state == "completed"
                && matches!(
                    receipt.result_code.as_str(),
                    "core_stop_requested"
                        | "core_force_sent"
                        | "core_force_outcome_unknown"
                        | "core_restart_aborted"
                )
        });
        let kind = if (status.manual_stop.is_some() && (status.core.running() || !stopped))
            || status
                .job
                .as_ref()
                .is_some_and(|job| matches!(job.state.as_str(), "stop_requested" | "startup"))
        {
            "stopping"
        } else if status.core.running() {
            "running"
        } else if status.core.protected_uncertainty() {
            // A live but unverified identity is not proof of a healthy running
            // Core and is not proof of exit either.
            "unknown"
        } else if stopped {
            "exited"
        } else {
            "none"
        };
        let elapsed_ms = status
            .core
            .identity
            .as_ref()
            .and_then(|identity| {
                let now = SystemTime::now()
                    .duration_since(UNIX_EPOCH)
                    .ok()?
                    .as_millis() as i64;
                u64::try_from(now.saturating_sub(identity.started_at)).ok()
            })
            .unwrap_or(0);
        CoreState {
            revision: status.revision.as_str().to_owned(),
            connected: true,
            kind: kind.into(),
            elapsed_ms,
            stop_elapsed_ms: status
                .manual_stop
                .as_ref()
                .and_then(|stop| stop.stop_elapsed_ms)
                .unwrap_or(0),
            code: None,
            signal: None,
            quit_requested: false,
            quit_confirmed: self.quit_confirmed.load(Ordering::Acquire),
            owned_pid: None,
        }
    }

    /// Normal GUI exit clears GUI-side control/SSE and submits nothing. It never
    /// stops a Core, cancels a reservation or waits for a child.
    pub fn normal_quit(&self) -> Result<(), Code> {
        if let Ok(mut cache) = self.cache.lock() {
            *cache = None;
        }
        self.quit_confirmed.store(false, Ordering::Release);
        Ok(())
    }

    pub fn cancel_quit(&self) -> Result<(), Code> {
        self.quit_confirmed.store(false, Ordering::Release);
        Ok(())
    }

    /// One explicit stop-and-quit submission. This is the only normal-exit path
    /// that submits a stop; callers wait for and report the typed outcome.
    #[cfg(test)]
    pub fn stop_and_quit_submit(&self) -> Result<Reply, ManagerError> {
        let status = self.quit_status()?;
        let revision = status.revision.clone();
        if let Some(manual) = &status.manual_stop {
            if !Self::confirmed_stop(&status, &manual.operation_id) {
                // A completed restart receipt or an unclassifiable active intent
                // may leave another Core running; never reinterpret it as stop.
                return Err(Code::TransactionBusy.into());
            }
            self.quit_confirmed.store(true, Ordering::Release);
            return Ok(Reply::success(
                manual.operation_id.clone(),
                crate::manager::ReplyResult::Accepted(crate::manager::CommandAccepted {
                    kind: "accepted".into(),
                    operation_id: manual.operation_id.clone(),
                    accepted_revision: revision,
                }),
            ));
        }
        let operation = OperationId::random()?;
        let reply = match &status.core.identity {
            Some(core) if status.core.running() || status.core.protected_uncertainty() => self
                .client
                .call(&Request::stop(
                    operation.clone(),
                    revision.clone(),
                    core.clone(),
                    true,
                ))
                .map_err(|code| ManagerError::uncertain(code, operation.clone()))?,
            _ => Reply::success(
                operation.clone(),
                crate::manager::ReplyResult::Accepted(crate::manager::CommandAccepted {
                    kind: "accepted".into(),
                    operation_id: operation,
                    accepted_revision: revision,
                }),
            ),
        };
        if reply.error.is_none() {
            self.quit_confirmed.store(true, Ordering::Release);
        }
        Ok(reply)
    }

    /// Explicit stop-and-quit flow shared by the Tauri command and its tests.
    /// `None` means there is no verified or protected instance to stop and the
    /// caller may exit immediately. A protected uncertainty with an identity is
    /// submitted and observed, never replaced by a synthetic completion.
    #[cfg(test)]
    pub fn stop_and_quit(&self) -> Result<Option<CommandOutcome>, ManagerError> {
        // Quit never recovers/spawns a manager just to manufacture a stop.
        let current = self.observe_status()?;
        if !current.core.running()
            && !current.core.protected_uncertainty()
            && current.manual_stop.is_none()
        {
            return Ok(None);
        }
        let reply = self.stop_and_quit_submit()?;
        if reply.error.is_some() {
            return Err(ManagerError::from_reply(&reply));
        }
        let accepted = match &reply.result {
            Some(crate::manager::ReplyResult::Accepted(value)) => value.operation_id.clone(),
            _ => return Err(Code::Protocol.into()),
        };
        let outcome = self.wait_stop_receipt(&accepted)?;
        Ok(Some(outcome))
    }

    /// Direct status for the quit path: no authority recovery and therefore no
    /// manager spawn merely to satisfy an exit.
    pub(crate) fn quit_status(&self) -> Result<ManagerStatus, ManagerError> {
        self.observe_status()
    }

    /// Reuse only a same-ID completed C8 stop receipt. A completed restart may
    /// have started another Core and is never a stop proof; old DTOs cannot
    /// distinguish an active intent, so callers must fail closed.
    pub(crate) fn confirmed_stop(status: &ManagerStatus, operation_id: &OperationId) -> bool {
        status.receipt(operation_id).is_some_and(|receipt| {
            receipt.state == "completed" && receipt.result_code == STOP_RECEIPT
        })
    }

    /// Submit the quit stop against the observed authority revision without a
    /// second recovery attempt. The accepted operation ID is authoritative.
    pub(crate) fn submit_stop_observed(
        &self,
        status: &ManagerStatus,
        identity: crate::manager::Identity,
    ) -> Result<OperationId, ManagerError> {
        let operation = OperationId::random()?;
        let reply = self
            .client
            .call(&Request::stop(
                operation.clone(),
                status.revision.clone(),
                identity,
                true,
            ))
            .map_err(|code| ManagerError::uncertain(code, operation.clone()))?;
        if reply.error.is_some() {
            return Err(ManagerError::from_reply(&reply));
        }
        match reply.result {
            // The ACK must name the exact operation just submitted. A valid but
            // different inner ID belongs to another operation: polling it could
            // reuse an unrelated completed stop receipt and authorize exit
            // without this Core's stop proof. A success without an ACK is the
            // same unproven case. Both keep the submitted ID so only that
            // receipt may ever be queried.
            Some(crate::manager::ReplyResult::Accepted(value))
                if value.operation_id == operation =>
            {
                Ok(value.operation_id)
            }
            _ => Err(ManagerError::uncertain(Code::Protocol, operation)),
        }
    }

    /// Observe the real C8 completion for this exact stop operation. A
    /// completed restart/other receipt is not a stop proof and fails busy; a
    /// polling timeout is a typed timeout, never a completed stop. In every
    /// case the accepted operation ID is the one retained for a retry/query.
    #[cfg(test)]
    pub(crate) fn wait_stop_receipt(
        &self,
        operation_id: &OperationId,
    ) -> Result<CommandOutcome, ManagerError> {
        self.wait_stop_receipt_within(operation_id, STOP_RECEIPT_BUDGET)
    }

    pub(crate) fn wait_stop_receipt_within(
        &self,
        operation_id: &OperationId,
        timeout: Duration,
    ) -> Result<CommandOutcome, ManagerError> {
        let deadline = Instant::now() + timeout;
        loop {
            let status = self.quit_status().map_err(|error| {
                crate::manager::recovery::bind_operation_error(error, operation_id)
            })?;
            if let Some(receipt) = status.receipt(operation_id) {
                if receipt.terminal() {
                    if receipt.state == "completed" && receipt.result_code == STOP_RECEIPT {
                        return Ok(CommandOutcome {
                            operation_id: operation_id.clone(),
                            state: receipt.state.clone(),
                            result_code: Some(receipt.result_code.clone())
                                .filter(|value| !value.is_empty()),
                            status,
                        });
                    }
                    let outcome = CommandOutcome {
                        operation_id: operation_id.clone(),
                        state: receipt.state.clone(),
                        result_code: Some(receipt.result_code.clone())
                            .filter(|value| !value.is_empty()),
                        status: status.clone(),
                    };
                    if receipt.state == "completed" {
                        return Err(ManagerError {
                            code: Code::TransactionBusy,
                            current_status: Some(Box::new(status)),
                            request_id: Some(operation_id.clone()),
                            frozen_reply: None,
                        });
                    }
                    return Err(outcome.into_error());
                }
            }
            if Instant::now() >= deadline {
                // Never project an unproven stop as success: the quit caller
                // must not exit while this Core may still be running.
                return Err(CommandOutcome {
                    operation_id: operation_id.clone(),
                    state: "failed".into(),
                    result_code: Some("timeout".into()),
                    status,
                }
                .into_error());
            }
            std::thread::sleep(Duration::from_millis(100));
        }
    }

    pub fn wait_command(
        &self,
        operation_id: &OperationId,
        timeout: Duration,
    ) -> Result<CommandOutcome, ManagerError> {
        let deadline = Instant::now() + timeout;
        loop {
            // Once accepted, every polling or transport failure must retain the
            // original operation ID so only that receipt may be queried.
            let status = self.recover_then_observe().map_err(|error| {
                crate::manager::recovery::bind_operation_error(error, operation_id)
            })?;
            if let Some(receipt) = status.receipt(operation_id) {
                if receipt.terminal() {
                    return Ok(CommandOutcome {
                        operation_id: operation_id.clone(),
                        state: receipt.state.clone(),
                        result_code: Some(receipt.result_code.clone())
                            .filter(|value| !value.is_empty()),
                        status,
                    });
                }
            }
            if Instant::now() >= deadline {
                return Ok(CommandOutcome {
                    operation_id: operation_id.clone(),
                    state: "failed".into(),
                    result_code: Some("timeout".into()),
                    status,
                });
            }
            std::thread::sleep(Duration::from_millis(100));
        }
    }

    /// Explicit force only. The caller must carry the exact confirmation; this
    /// path never reads current status to invent a newer target.
    pub fn force_stop(
        &self,
        target: crate::manager::ForceStopTarget,
        request_id: OperationId,
    ) -> Result<Reply, ManagerError> {
        let hello = self.hello()?;
        if !hello.supports(crate::manager::CAPABILITY_FORCE_STOP) {
            return Err(Code::Unsupported.into());
        }
        let request = Request::force_stop(request_id.clone(), target)?;
        self.client
            .call(&request)
            .map_err(|code| ManagerError::uncertain(code, request_id))
    }

    pub fn configure_target(
        &self,
        revision: Revision,
        target: crate::manager::LaunchTarget,
        request_id: OperationId,
    ) -> Result<Reply, ManagerError> {
        self.client
            .call(&Request::configure_target(
                request_id.clone(),
                revision,
                target,
            )?)
            .map_err(|code| ManagerError::uncertain(code, request_id))
    }

    pub(crate) fn runtime(&self) -> Option<&Runtime> {
        self.runtime.as_ref()
    }

    pub(crate) fn runtime_configure(
        &self,
        expected: &crate::services::Identity,
        status: &ManagerStatus,
        target: &crate::manager::LaunchTarget,
    ) -> Result<ManagerStatus, ManagerError> {
        let runtime = self.require_runtime().map_err(ManagerError::from)?;
        if !status.identity_matches(expected.pid, expected.started_at) {
            return Err(Code::CoreIdentityMismatch.into());
        }
        let identity = status
            .core
            .identity
            .clone()
            .ok_or(ManagerError::from(Code::CoreIdentityUnverified))?;
        runtime.configure_target_confirmed_for(
            status.revision.clone(),
            target.clone(),
            Some(identity),
        )
    }

    pub(crate) fn restart_now(
        &self,
        id: OperationId,
        revision: Revision,
        core: crate::manager::Identity,
        candidate_id: String,
        confirmed_inflight: bool,
    ) -> Result<Reply, ManagerError> {
        self.client
            .call(&Request::restart_now(
                id.clone(),
                revision,
                core,
                candidate_id,
                confirmed_inflight,
            ))
            .map_err(|code| ManagerError::uncertain(code, id))
    }

    pub fn compat_stop(
        &self,
        force: bool,
        force_target: Option<crate::manager::ForceStopTarget>,
    ) -> Result<CoreState, ManagerError> {
        if force {
            let target = force_target.ok_or(Code::InvalidRequest)?;
            let reply = self.force_stop(target.clone(), OperationId::random()?)?;
            if reply.error.is_some() {
                return Err(ManagerError::from_reply(&reply));
            }
            return Ok(CoreState {
                revision: target.expected_revision.as_str().to_owned(),
                connected: true,
                kind: "stopping".into(),
                elapsed_ms: 0,
                stop_elapsed_ms: self
                    .cached()
                    .and_then(|value| value.manual_stop)
                    .and_then(|value| value.stop_elapsed_ms)
                    .unwrap_or(0),
                code: None,
                signal: None,
                quit_requested: false,
                quit_confirmed: self.quit_confirmed.load(Ordering::Acquire),
                owned_pid: None,
            });
        }
        if let Some(runtime) = self.runtime.as_ref() {
            runtime.ensure_started()?;
        }
        let status = self.status()?;
        let Some(core) = status
            .core
            .identity
            .clone()
            .filter(|_| status.core.running() || status.core.protected_uncertainty())
        else {
            return Ok(self.project(&status));
        };
        let id = OperationId::random()?;
        let reply = self
            .client
            .call(&Request::stop(
                id.clone(),
                status.revision.clone(),
                core,
                true,
            ))
            .map_err(|code| ManagerError::uncertain(code, id))?;
        if reply.error.is_some() {
            return Err(ManagerError::from_reply(&reply));
        }
        Ok(self.project(&status))
    }

    pub fn stop_expected(
        &self,
        expected: &crate::services::Identity,
        confirmed_inflight: bool,
    ) -> Result<Reply, ManagerError> {
        if let Some(runtime) = self.runtime.as_ref() {
            runtime.ensure_started()?;
        }
        let status = self.status()?;
        let Some(core) = status.core.identity.clone() else {
            return Err(Code::CoreNotOwned.into());
        };
        if core.pid != expected.pid || core.started_at != expected.started_at as i64 {
            return Err(Code::CoreIdentityMismatch.into());
        }
        let id = OperationId::random()?;
        self.client
            .call(&Request::stop(
                id.clone(),
                status.revision,
                core,
                confirmed_inflight,
            ))
            .map_err(|code| ManagerError::uncertain(code, id))
    }

    pub fn wait_stopped(
        &self,
        operation_id: &OperationId,
        expected: &crate::services::Identity,
        timeout: Duration,
    ) -> Result<ManagerStatus, ManagerError> {
        let deadline = Instant::now() + timeout;
        loop {
            // The stop was already accepted; every later poll failure belongs to
            // that exact operation and must never look like a new request.
            let status = self.recover_then_observe().map_err(|error| {
                crate::manager::recovery::bind_operation_error(error, operation_id)
            })?;
            let still = status.core.identity.as_ref().is_some_and(|core| {
                core.pid == expected.pid && core.started_at == expected.started_at as i64
            });
            if !still && status.manual_stop.is_none() {
                // The terminal observation is authoritative: callers must not
                // issue a later state query that could lose this success.
                return Ok(status);
            }
            if Instant::now() >= deadline {
                return Err(ManagerError {
                    code: Code::Timeout,
                    current_status: Some(Box::new(status)),
                    request_id: Some(operation_id.clone()),
                    frozen_reply: None,
                });
            }
            std::thread::sleep(Duration::from_millis(100));
        }
    }

    pub fn start(&self, store: &SettingsStore) -> Result<CoreState, ManagerError> {
        let runtime = self.require_runtime().map_err(ManagerError::from)?;
        runtime.ensure_started()?;
        let status = self.status()?;
        if status.core.running() {
            return Ok(self.project(&status));
        }
        if status.manual_stop.is_some() {
            return Err(Code::TransactionBusy.into());
        }
        // The persisted default-vs-explicit selection is distinct from the
        // effective manager target. A failed first init must retry from the
        // original default selection even though an approved target is already
        // persisted for reopen.
        let selected = store.selected_settings().map_err(ManagerError::from)?;
        let settings = store.runtime_settings().map_err(ManagerError::from)?;
        let paths = store.paths_for(&settings).map_err(ManagerError::from)?;
        let source = match settings.router_source {
            RouterSource::Bundled => "bundled",
            RouterSource::Custom => "custom",
        };
        let matching_target = status.launch_target.as_ref().filter(|target| {
            target.source == source
                && std::path::Path::new(&target.config_path) == paths.config
                && std::path::Path::new(&target.state_dir) == paths.state
        });
        let (candidate_id, mut current) = match settings.router_source {
            RouterSource::Custom => match matching_target {
                Some(target) => {
                    // The manager launch target is the approved custom copy;
                    // re-registering its private path would create a different
                    // candidate and violate the cross-GUI authority.
                    runtime.candidate_for_id(Some(&target.candidate_id))?;
                    (target.candidate_id.clone(), status.clone())
                }
                None => {
                    let submitted = if selected.router_source == RouterSource::Custom {
                        &selected
                    } else {
                        &settings
                    };
                    let revision = settings_revision(submitted).map_err(ManagerError::from)?;
                    let registered = runtime.register_custom(
                        &submitted.router_path,
                        revision,
                        &status.revision,
                    )?;
                    let completed = self
                        .status_at_revision(&registered.completed_revision)
                        .map_err(|error| {
                            crate::manager::recovery::bind_operation_error(
                                error,
                                &registered.operation_id,
                            )
                        })?;
                    (registered.candidate.candidate_id, completed)
                }
            },
            RouterSource::Bundled => {
                let prepared = runtime.prepare_candidate(Some(&status.revision))?;
                (prepared.candidate_id, prepared.status)
            }
        };
        let target = crate::manager::LaunchTarget {
            config_path: paths.config.to_string_lossy().into_owned(),
            state_dir: paths.state.to_string_lossy().into_owned(),
            source: source.into(),
            candidate_id: candidate_id.clone(),
        };
        if current.launch_target.as_ref() != Some(&target) {
            current = runtime.configure_target_confirmed(current.revision, target)?;
        }
        let default_only = selected.router_source == RouterSource::Bundled
            && selected.config_path.is_none()
            && selected.state_dir.is_none()
            // The authority overlay may already approve a custom target or an
            // explicit non-default path from another GUI. A fresh default init
            // is only for the original default paths, never for a custom or
            // partial authority target.
            && settings.router_source == RouterSource::Bundled
            && {
                let defaults = store.paths_for(&selected).map_err(ManagerError::from)?;
                paths.config == defaults.config && paths.state == defaults.state
            };
        if default_only {
            match bootstrap::classify(&paths.config, &paths.state, false)
                .map_err(ManagerError::from)?
            {
                bootstrap::BootstrapDecision::Fresh => {
                    current = runtime.run_tool_confirmed(
                        current.revision,
                        "init",
                        candidate_id.clone(),
                    )?;
                }
                bootstrap::BootstrapDecision::Existing => {}
                bootstrap::BootstrapDecision::NeedsRepair => return Err(Code::ConfigInvalid.into()),
            }
        }
        let approved_candidate = current
            .launch_target
            .as_ref()
            .filter(|target| {
                target.source == source
                    && std::path::Path::new(&target.config_path) == paths.config
                    && std::path::Path::new(&target.state_dir) == paths.state
            })
            .map(|target| target.candidate_id.clone())
            .ok_or(Code::Protocol)?;
        let status = runtime.start_confirmed(current.revision, approved_candidate)?;
        Ok(self.project(&status))
    }

    pub fn integrate(
        &self,
        store: &SettingsStore,
        version: crate::opencode::Version,
    ) -> Result<String, ManagerError> {
        self.integrate_reserved(store, version)
    }

    pub fn log_tail(&self, n: usize) -> Result<String, Code> {
        if n > 200 {
            return Err(Code::SettingsInvalid);
        }
        if n == 0 {
            return Ok(String::new());
        }
        let path = self
            .paths
            .as_ref()
            .map(|paths| paths.core_log.clone())
            .unwrap_or_else(|| std::env::temp_dir().join("sluice-core.log"));
        let mut file = match crate::paths::open_private(&path) {
            Ok(file) => file,
            Err(error) if error.kind() == std::io::ErrorKind::NotFound => return Ok(String::new()),
            Err(_) => return Err(Code::Io),
        };
        let mut pos = file.metadata().map_err(|_| Code::Io)?.len();
        let mut chunks = Vec::new();
        let mut lines = 0;
        while pos > 0 && lines <= n {
            let size = pos.min(8192) as usize;
            pos -= size as u64;
            file.seek(SeekFrom::Start(pos)).map_err(|_| Code::Io)?;
            let mut chunk = vec![0; size];
            file.read_exact(&mut chunk).map_err(|_| Code::Io)?;
            lines += chunk.iter().filter(|&&byte| byte == b'\n').count();
            chunks.push(chunk);
        }
        let bytes: Vec<u8> = chunks.into_iter().rev().flatten().collect();
        let text = String::from_utf8_lossy(&bytes);
        let lines: Vec<_> = text.split_inclusive('\n').collect();
        Ok(lines[lines.len().saturating_sub(n)..].concat())
    }

    pub fn manager_action(&self, action: ManagerAction) -> Result<Reply, ManagerError> {
        self.manager_action_with_id(action, OperationId::random()?)
    }

    pub fn manager_action_with_id(
        &self,
        action: ManagerAction,
        id: OperationId,
    ) -> Result<Reply, ManagerError> {
        action
            .validate_preflight()
            .map_err(|code| ManagerError::uncertain(code, id.clone()))?;
        let result = (|| match action {
            ManagerAction::ForceStop { target } => self.force_stop(target, id.clone()),
            ManagerAction::ConfigureTarget {
                expected_revision,
                config_path,
                state_dir,
                source,
                candidate_id,
            } => {
                let target = crate::manager::LaunchTarget {
                    config_path,
                    state_dir,
                    source,
                    candidate_id,
                };
                let status = self.recover_then_observe()?;
                if status.protected_running() && status.launch_target.as_ref() != Some(&target) {
                    return Err(Code::CoreRunning.into());
                }
                let reply = self.configure_target(expected_revision, target, id.clone())?;
                if reply.error.is_none() {
                    if let Ok(refreshed) = self.status() {
                        self.remember(&refreshed);
                    }
                }
                Ok(reply)
            }
            ManagerAction::HandoffManager {
                expected_revision,
                candidate_id,
            } => {
                let runtime = self.require_runtime().map_err(ManagerError::from)?;
                let status = self.recover_then_observe()?;
                if status.revision != expected_revision {
                    return Err(ManagerError {
                        code: Code::RevisionConflict,
                        current_status: Some(Box::new(status)),
                        request_id: None,
                        frozen_reply: None,
                    });
                }
                if status.active_transaction() {
                    return Err(Code::TransactionBusy.into());
                }
                let (accepted, successor) = runtime.handoff_and_restart_with_id(
                    &candidate_id,
                    Some(&expected_revision),
                    id.clone(),
                )?;
                self.remember(&successor);
                Ok(Reply::success(
                    id.clone(),
                    crate::manager::ReplyResult::Accepted(accepted),
                ))
            }
            other => {
                // Every non-force typed action shares the safe startup recovery;
                // the force arm above never reaches it or spawns a manager.
                self.recover_authority()?;
                let request = other.into_request(id.clone())?;
                self.client
                    .call(&request)
                    .map_err(|code| ManagerError::uncertain(code, id.clone()))
            }
        })();
        result.and_then(|reply| {
            // Only direct mutation replies arrive here. Recovery queries keep
            // their separate frozen frame IDs inside ManagerError unchanged.
            if reply.error.is_none()
                && !matches!(&reply.result, Some(crate::manager::ReplyResult::Accepted(value)) if value.operation_id == id)
            {
                return Err(ManagerError::uncertain(Code::Protocol, id.clone()));
            }
            Ok(reply)
        }).map_err(|mut error| {
            // A complete recovery/prerequisite binding or rejected query has
            // its own context. B identifies only an otherwise unbound failure.
            if error.request_id.is_none() {
                error.request_id = Some(id);
            }
            error
        })
    }
}

pub(crate) fn settings_revision(settings: &Settings) -> Result<Revision, Code> {
    let raw = serde_json::to_vec(settings).map_err(|_| Code::SettingsInvalid)?;
    if raw.is_empty() {
        return Err(Code::SettingsInvalid);
    }
    let mut hash = 0xcbf29ce484222325u64;
    for byte in raw {
        hash ^= byte as u64;
        hash = hash.wrapping_mul(0x100000001b3);
    }
    Ok(Revision::from_u64(hash.max(1)))
}

impl CoreOwnership for CoreManager {
    fn app_source(&self) -> Option<PathBuf> {
        self.runtime
            .as_ref()
            .and_then(Runtime::app_source)
            .map(Path::to_path_buf)
    }

    fn prepare_mutation(&self) -> Result<(), ManagerError> {
        self.recover_authority()
    }

    fn with_running(
        &self,
        update: &mut dyn FnMut(bool) -> Result<(), ManagerError>,
    ) -> Result<(), ManagerError> {
        if self.legacy {
            return update(false);
        }
        let status = self.recover_then_observe()?;
        let running = status.core.running()
            || status.core.protected_uncertainty()
            || status.manual_stop.is_some();
        update(running)
    }

    fn observe(&self) -> Result<Option<crate::settings::AuthorityObservation>, ManagerError> {
        if self.legacy {
            return Ok(None);
        }
        let status = self.status()?;
        Ok(Some(crate::settings::AuthorityObservation {
            revision: status.revision.clone(),
            target: status.launch_target,
        }))
    }

    /// Quit resolves settings and paths while the GUI is exiting: one direct
    /// status observation, no authority recovery and no manager spawn.
    fn observe_quit(&self) -> Result<Option<crate::settings::AuthorityObservation>, ManagerError> {
        if self.legacy {
            return Ok(None);
        }
        let status = self.observe_status()?;
        Ok(Some(crate::settings::AuthorityObservation {
            revision: status.revision.clone(),
            target: status.launch_target,
        }))
    }

    fn candidate_path(&self, candidate_id: &str) -> Option<PathBuf> {
        self.runtime
            .as_ref()
            .and_then(|runtime| runtime.candidate_for_id(Some(candidate_id)).ok())
            .map(|candidate| candidate.path)
    }

    fn configure(
        &self,
        expected: Option<&Revision>,
        previous: &Settings,
        next: &Settings,
    ) -> Result<(), ManagerError> {
        let paths_changed = previous.config_path != next.config_path
            || previous.state_dir != next.state_dir
            || previous.router_source != next.router_source
            || previous.router_path != next.router_path;
        if !paths_changed {
            return Ok(());
        }
        let Some(runtime) = self.runtime.as_ref() else {
            return Ok(());
        };
        if expected.is_none() {
            return Err(Code::ConnectFailed.into());
        }
        let status = self.recover_then_observe()?;
        if expected != Some(&status.revision) {
            return Err(ManagerError {
                code: Code::RevisionConflict,
                current_status: Some(Box::new(status)),
                request_id: None,
                frozen_reply: None,
            });
        }
        if status.core.running()
            || status.core.protected_uncertainty()
            || status.manual_stop.is_some()
        {
            return Err(Code::CoreRunning.into());
        }
        let (candidate_id, current) = match next.router_source {
            RouterSource::Custom => {
                // Bind the staged private snapshot to the exact submitted edit,
                // not an older shared observation.
                let revision = settings_revision(next).map_err(ManagerError::from)?;
                let registered =
                    runtime.register_custom(&next.router_path, revision, &status.revision)?;
                let completed = self
                    .status_at_revision(&registered.completed_revision)
                    .map_err(|error| {
                        crate::manager::recovery::bind_operation_error(
                            error,
                            &registered.operation_id,
                        )
                    })?;
                (registered.candidate.candidate_id, completed)
            }
            RouterSource::Bundled => {
                let prepared = runtime.prepare_candidate(expected)?;
                (prepared.candidate_id, prepared.status)
            }
        };
        let base = runtime.base_dir().ok_or(Code::Unsupported)?;
        let target = crate::manager::LaunchTarget {
            config_path: next
                .config_path
                .clone()
                .unwrap_or_else(|| base.join("config.toml").to_string_lossy().into_owned()),
            state_dir: next
                .state_dir
                .clone()
                .unwrap_or_else(|| base.join("state").to_string_lossy().into_owned()),
            source: match next.router_source {
                RouterSource::Bundled => "bundled".into(),
                RouterSource::Custom => "custom".into(),
            },
            candidate_id,
        };
        if current.launch_target.as_ref() == Some(&target) {
            return Ok(());
        }
        runtime.configure_target_confirmed(current.revision, target)?;
        Ok(())
    }
}

pub fn request_exit(app: &tauri::AppHandle) {
    #[cfg(debug_assertions)]
    {
        let _ =
            crate::lifecycle_probe::observe_exit(crate::lifecycle_probe::ExitEvent::OrdinaryQuit);
    }
    if let Some(control) = app.try_state::<crate::control::ControlClient>() {
        if control.cancel_all().is_err() {
            eprintln!("failed to cancel GUI control/SSE before exit");
        }
    }
    if let Some(core) = app.try_state::<Arc<CoreManager>>() {
        let _ = core.normal_quit();
    }
    app.exit(0);
}

#[tauri::command]
pub fn gui_quit(app: tauri::AppHandle) {
    request_exit(&app);
}

pub fn monitor(core: &Arc<CoreManager>, app: tauri::AppHandle) {
    let weak = Arc::downgrade(core);
    std::thread::spawn(move || {
        let mut last_core: Option<CoreState> = None;
        while let Some(core) = weak.upgrade() {
            let snapshot = core.manager_snapshot();
            let _ = app.emit("manager-state", &snapshot);
            if last_core.as_ref() != Some(&snapshot.core) {
                last_core = Some(snapshot.core.clone());
                let _ = app.emit("core-state", &snapshot.core);
            }
            drop(core);
            std::thread::sleep(Duration::from_millis(500));
        }
    });
}

#[tauri::command]
pub async fn core_status(app: tauri::AppHandle) -> Result<CoreState, ManagerError> {
    // The owned C4 trial runs no manager: report "unknown" instead of failing the read.
    #[cfg(debug_assertions)]
    if app.state::<Arc<SettingsStore>>().c4_trial() {
        return tauri::async_runtime::spawn_blocking(move || {
            Ok(app.state::<Arc<CoreManager>>().manager_snapshot().core)
        })
        .await
        .map_err(|_| Code::Io)?;
    }
    tauri::async_runtime::spawn_blocking(move || app.state::<Arc<CoreManager>>().state())
        .await
        .map_err(|_| Code::Io)?
}

#[tauri::command]
pub async fn core_start(app: tauri::AppHandle) -> Result<CoreState, ManagerError> {
    #[cfg(debug_assertions)]
    crate::g2_probe::report(crate::g2_probe::Step::CoreStart, true);
    tauri::async_runtime::spawn_blocking(move || {
        let store = app.state::<Arc<SettingsStore>>();
        let _operation = store.reserve().map_err(ManagerError::from)?;
        app.state::<Arc<CoreManager>>().start(&store)
    })
    .await
    .map_err(|_| Code::Io)?
}

#[tauri::command(rename_all = "snake_case")]
pub async fn core_stop(
    force: bool,
    force_target: Option<crate::manager::ForceStopTarget>,
    app: tauri::AppHandle,
) -> Result<CoreState, ManagerError> {
    tauri::async_runtime::spawn_blocking(move || {
        app.state::<Arc<CoreManager>>()
            .compat_stop(force, force_target)
    })
    .await
    .map_err(|_| ManagerError::from(Code::Io))?
}

#[tauri::command]
pub fn core_log_tail(n: usize, core: tauri::State<'_, Arc<CoreManager>>) -> Result<String, Code> {
    core.log_tail(n)
}

#[tauri::command]
pub fn core_quit_cancel(core: tauri::State<'_, Arc<CoreManager>>) -> Result<(), Code> {
    core.cancel_quit()
}

#[tauri::command]
pub async fn core_quit_confirm(app: tauri::AppHandle) -> Result<CommandOutcome, ManagerError> {
    // Discover the real external instance first so quit binds the captured
    // config/state paths. This never spawns a manager or a Core.
    let discovery = app.state::<Arc<SettingsStore>>().inner().clone();
    let _ = crate::services::discover(discovery).await;
    tauri::async_runtime::spawn_blocking(move || {
        let store = app.state::<Arc<SettingsStore>>().inner().clone();
        let core = app.state::<Arc<CoreManager>>().inner().clone();
        // `Ok` is the only exit permission: a same-ID completed C8 stop proof,
        // or an observed authority that positively has no running Core. Any
        // timeout, non-completed receipt or unknown authority returns Err and
        // leaves the GUI running instead of exiting over a live Core.
        let outcome = quit_authorization(&store, &core)?;
        app.exit(0);
        Ok(outcome)
    })
    .await
    .map_err(|_| ManagerError::from(Code::Io))?
}

#[cfg(test)]
mod tests;
