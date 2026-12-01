use super::{
    client::{connect_until, read_exact_until, write_all_until},
    code_from_manager, code_token,
    coordination::CoordinationBinding,
    coordination::CoordinationResult,
    coordination::FormatSet,
    coordination::OperationResult,
    coordination::RESULT_CUSTOM_REGISTERED,
    coordination::STATE_COMPLETED,
    coordination::STATE_FAILED,
    decode_frame, decode_reply, exact_object,
    hash::sha256_reader,
    recovery::bind_operation_error,
    recovery::decode_manager_recovery,
    recovery::HandoffBinding,
    recovery::ManagerRecoverySelection,
    required, ManagerClient, ManagerError, ManagerStatus, Method, OperationId, ReplyResult,
    Request, Revision, MAX_FRAME_BYTES, PROTOCOL_VERSION,
};
use crate::{error::Code, settings::RouterSource};
use serde::Deserialize;
use std::{
    ffi::CString,
    fs::{self, File, OpenOptions},
    io::{Read, Write},
    os::{
        fd::{AsRawFd, FromRawFd},
        unix::{
            ffi::OsStrExt,
            fs::{FileTypeExt, MetadataExt, OpenOptionsExt, PermissionsExt},
            process::CommandExt,
        },
    },
    path::{Component, Path, PathBuf},
    process::{Command, Stdio},
    sync::{Arc, Mutex},
    time::{Duration, Instant},
};

const CLI_LIMIT: usize = 64 * 1024;
/// The migration may spend up to 40 s asking a legacy Core to finish its normal
/// shutdown; the CLI subprocess must outlive that budget.
const CLI_TIMEOUT: Duration = Duration::from_secs(75);
const MIGRATION_STDERR_LIMIT: usize = 8 * 1024;
const MIGRATION_EXIT: i32 = 3;
const MANAGER_START_TIMEOUT: Duration = Duration::from_secs(3);
/// Retirement talks to one manager endpoint for at most this long per exchange.
const RETIRE_IO_TIMEOUT: Duration = Duration::from_secs(3);
/// The Go owner bounds a private runtime manifest to the same size.
const RUNTIME_MANIFEST_LIMIT: usize = 64 * 1024;
#[cfg(not(test))]
const HANDOFF_TIMEOUT: Duration = Duration::from_secs(10);
#[cfg(test)]
const HANDOFF_TIMEOUT: Duration = Duration::from_secs(2);
/// The manager keeps waiting up to ten minutes for a live Core whose control
/// listener is still closed (a first start that migrates state); the GUI waits
/// a little longer so the start completes through its normal success path.
const START_CONFIRM_TIMEOUT: Duration = Duration::from_secs(10 * 60 + 30);
#[cfg(not(test))]
const MANAGER_EXIT_TIMEOUT: Duration = Duration::from_secs(15);
#[cfg(test)]
const MANAGER_EXIT_TIMEOUT: Duration = Duration::from_secs(2);
#[cfg(not(test))]
const COORDINATION_TIMEOUT: Duration = Duration::from_secs(60);
#[cfg(test)]
const COORDINATION_TIMEOUT: Duration = Duration::from_secs(2);

#[derive(Clone, Debug, PartialEq, Eq)]
pub struct ManagerPaths {
    pub root: PathBuf,
    pub versions: PathBuf,
    pub logs: PathBuf,
    pub socket: PathBuf,
    pub lock: PathBuf,
    pub state: PathBuf,
    pub manager_log: PathBuf,
    pub core_log: PathBuf,
}

impl ManagerPaths {
    pub fn for_home(home: &Path) -> Self {
        let root = crate::paths::data_root(home).join("runtime");
        Self::for_root(root)
    }

    pub fn for_root(root: PathBuf) -> Self {
        Self {
            versions: root.join("versions"),
            logs: root.join("logs"),
            socket: root.join("manager.sock"),
            lock: root.join("manager.lock"),
            state: root.join("manager-state.json"),
            manager_log: root.join("logs").join("manager.log"),
            core_log: root.join("logs").join("core-stdio.log"),
            root,
        }
    }

    fn valid_lock(&self) -> bool {
        if self.lock == self.root.join("manager.lock") {
            return true;
        }
        #[cfg(debug_assertions)]
        if self.lock == self.root.join("test-manager.lock") {
            return true;
        }
        false
    }
    pub fn validate(&self) -> Result<(), Code> {
        if !self.root.is_absolute()
            || self.socket != self.root.join("manager.sock")
            || !self.valid_lock()
            || self.state != self.root.join("manager-state.json")
            || self.versions != self.root.join("versions")
        {
            return Err(Code::Unsupported);
        }
        Ok(())
    }
}

#[derive(Clone, Debug, PartialEq, Eq)]
pub struct PreparedCandidate {
    pub candidate_id: String,
    pub status: ManagerStatus,
}

#[derive(Clone, Debug, PartialEq, Eq)]
pub struct RegisteredCandidate {
    pub candidate: Candidate,
    pub operation_id: OperationId,
    pub completed_revision: Revision,
    pub settings_revision: Revision,
}

#[derive(Clone, Debug, Deserialize, PartialEq, Eq)]
pub struct Candidate {
    pub candidate_id: String,
    pub path: PathBuf,
    pub manifest_path: PathBuf,
    pub build: super::Build,
    pub formats: FormatSet,
    #[serde(default)]
    pub auto_eligible: bool,
    #[serde(default)]
    pub settings_revision: Option<String>,
}

/// Manager bootstrap and recovery seam. The GUI never copies, stages or
/// executes an arbitrary path; the Go supervisor owns selection, staging and
/// the fixed successor argv, and every returned private copy is re-validated
/// here before it is used as a spawn selection.
type SpawnHook = Arc<dyn Fn(&ManagerRecoverySelection) -> Result<(), ManagerError> + Send + Sync>;

/// Asks the resident manager of exactly this build to exit in order. An error
/// means nothing was signalled and the caller keeps the current manager.
type RetireHook = Arc<dyn Fn(&super::Build) -> Result<(), ManagerError> + Send + Sync>;

#[derive(Clone)]
pub struct Runtime {
    pub paths: ManagerPaths,
    home: PathBuf,
    builtin_router: Option<PathBuf>,
    app_source: Option<PathBuf>,
    client: ManagerClient,
    candidate: Arc<Mutex<Option<Candidate>>>,
    spawner: SpawnHook,
    retire: RetireHook,
    #[cfg(debug_assertions)]
    lifecycle: Option<crate::lifecycle_probe::Guard>,
}

impl Runtime {
    pub fn discover(home: PathBuf, executable: &Path) -> Self {
        let paths = ManagerPaths::for_home(&home);
        let builtin_router =
            crate::core::binary::resolve(RouterSource::Bundled, "", executable).ok();
        let app_source = app_bundle(executable);
        let client = ManagerClient::new(paths.socket.clone());
        let spawn_paths = paths.clone();
        let spawn_home = home.clone();
        let spawner: SpawnHook =
            Arc::new(move |selection| spawn_manager_process(&spawn_paths, &spawn_home, selection));
        let retire_paths = paths.clone();
        let retire: RetireHook =
            Arc::new(move |build| retire_manager_process(&retire_paths, build));
        Self {
            paths,
            home,
            builtin_router,
            app_source,
            client,
            candidate: Arc::new(Mutex::new(None)),
            spawner,
            retire,
            #[cfg(debug_assertions)]
            lifecycle: None,
        }
    }

    #[cfg(debug_assertions)]
    pub fn discover_fixture(guard: crate::lifecycle_probe::Guard) -> Result<Self, Code> {
        guard.revalidate()?;
        let mut runtime = Self::discover(guard.home().into(), &guard.gui());
        runtime.paths = ManagerPaths::for_root(guard.runtime().into());
        runtime.paths.lock = guard.runtime().join("test-manager.lock");
        runtime.client = ManagerClient::new(runtime.paths.socket.clone());
        // The lifecycle probe owns its manager processes; it never signals one.
        runtime.retire = Arc::new(|_| Err(Code::Unsupported.into()));
        let paths = runtime.paths.clone();
        let context = guard.clone();
        runtime.spawner = Arc::new(move |selection| {
            context.admit_fixed_creation().map_err(ManagerError::from)?;
            let mut retained = None;
            let command = {
                let mut configure = |log: File, command: &mut Command| -> Result<(), Code> {
                    let mut fixed = crate::lifecycle_probe::FixedStdio::manager(log)?;
                    fixed.configure(command)?;
                    retained = Some(fixed);
                    Ok(())
                };
                manager_command_with_stdio(
                    &paths,
                    context.home(),
                    selection,
                    Some(context.runtime()),
                    Some(&mut configure),
                )?
            };
            let fixed = retained.ok_or_else(|| ManagerError::from(Code::Io))?;
            let (operation, revision) = match &selection.handoff {
                Some(binding) => (
                    binding.operation_id.as_str(),
                    binding
                        .accepted_revision
                        .as_str()
                        .parse::<u64>()
                        .map_err(|_| Code::Protocol)?,
                ),
                None => ("", 0),
            };
            context
                .spawn_fixture_manager(command, fixed, operation, revision)
                .map_err(ManagerError::from)
        });
        runtime.lifecycle = Some(guard);
        Ok(runtime)
    }
    fn guard_context(&self) -> Result<(), Code> {
        #[cfg(debug_assertions)]
        {
            if crate::lifecycle_probe::requested() && self.lifecycle.is_none() {
                return Err(Code::SettingsInvalid);
            }
            if let Some(guard) = &self.lifecycle {
                guard.revalidate()?;
            }
        }
        Ok(())
    }

    #[cfg(test)]
    pub fn with_client(paths: ManagerPaths, home: PathBuf, client: ManagerClient) -> Self {
        Self {
            paths,
            home,
            builtin_router: None,
            app_source: None,
            client,
            candidate: Arc::new(Mutex::new(None)),
            spawner: Arc::new(|_| Err(Code::Unsupported.into())),
            retire: Arc::new(|_| Err(Code::Unsupported.into())),
            #[cfg(debug_assertions)]
            lifecycle: None,
        }
    }

    #[cfg(test)]
    pub(crate) fn with_spawner(mut self, spawner: SpawnHook) -> Self {
        self.spawner = spawner;
        self
    }

    #[cfg(test)]
    pub(crate) fn with_retire(mut self, retire: RetireHook) -> Self {
        self.retire = retire;
        self
    }

    #[cfg(test)]
    pub(crate) fn with_tools(mut self, router: PathBuf, app: PathBuf) -> Self {
        self.builtin_router = Some(router);
        self.app_source = Some(app);
        self
    }

    #[cfg(test)]
    pub(crate) fn seed_cached_candidate(&self, candidate: Candidate) {
        *self.candidate.lock().unwrap() = Some(candidate);
    }

    pub(crate) fn cached_candidate_id(&self) -> Option<String> {
        self.candidate.lock().ok().and_then(|value| {
            value
                .as_ref()
                .map(|candidate| candidate.candidate_id.clone())
        })
    }

    pub fn client(&self) -> ManagerClient {
        self.client.clone()
    }

    pub fn base_dir(&self) -> Option<PathBuf> {
        self.paths.root.parent().map(Path::to_path_buf)
    }

    pub fn hello(&self) -> Result<super::HelloResult, Code> {
        self.guard_context()?;
        let reply = self.client.call(&Request::hello(OperationId::random()?))?;
        if let Some(error) = &reply.error {
            return Err(code_from_manager(&error.code));
        }
        match reply.result {
            Some(ReplyResult::Hello(value)) => {
                value.validate()?;
                if value.manager_ipc.major != 1 {
                    return Err(Code::Unsupported);
                }
                Ok(value)
            }
            _ => Err(Code::Protocol),
        }
    }

    pub fn status(&self) -> Result<ManagerStatus, Code> {
        self.guard_context()?;
        let reply = self.client.call(&Request::status(OperationId::random()?))?;
        match reply.result {
            Some(ReplyResult::Status(value)) => {
                value.status.validate()?;
                Ok(value.status)
            }
            _ => Err(Code::Protocol),
        }
    }

    /// Ensure one authority owner exists. An uncertain or occupied socket is
    /// never treated as permission to launch a second manager/Core. A cold
    /// start asks the Go supervisor for the single recovery selection, validates
    /// that private copy, spawns it at most once and requires a successful hello.
    /// A handoff selection must additionally complete its original operation.
    pub fn ensure_started(&self) -> Result<super::HelloResult, ManagerError> {
        match self.hello() {
            Ok(hello) => return Ok(hello),
            Err(code) if !matches!(code, Code::ConnectFailed | Code::Timeout) => {
                return Err(code.into())
            }
            Err(_) => {}
        }
        let socket_exists = match fs::symlink_metadata(&self.paths.socket) {
            Ok(meta) => {
                if meta.file_type().is_symlink()
                    || !meta.file_type().is_socket()
                    || meta.uid() != unsafe { libc::getuid() }
                {
                    return Err(Code::Unsupported.into());
                }
                true
            }
            Err(error) if error.kind() == std::io::ErrorKind::NotFound => false,
            Err(_) => return Err(Code::Io.into()),
        };
        let lock_held = manager_lock_held(&self.paths.lock)?;
        if lock_held {
            // A manager is starting or owns the socket; never race it.
            return self.wait_hello(MANAGER_START_TIMEOUT, None);
        }
        if socket_exists {
            // Only a refused/absent private socket with no lock is a safely
            // replaceable stale endpoint. Timeouts and other I/O stay unknown.
            match std::os::unix::net::UnixStream::connect(&self.paths.socket) {
                Err(error) if error.kind() == std::io::ErrorKind::ConnectionRefused => {}
                _ => return Err(Code::ConnectFailed.into()),
            }
        }
        let selection = self.resolve_manager()?;
        self.spawn_selection(&selection)?;
        let operation_id = selection
            .handoff
            .as_ref()
            .map(|binding| binding.operation_id.clone());
        let hello = self.wait_hello(MANAGER_START_TIMEOUT, operation_id.as_ref())?;
        if hello.manager_build != selection.candidate.build || hello.manager_ipc.major != 1 {
            return Err(bound_code(
                Code::CoreIdentityMismatch,
                operation_id.as_ref(),
            ));
        }
        if let Some(binding) = &selection.handoff {
            let result = self.wait_handoff_result(binding, HANDOFF_TIMEOUT)?;
            self.verify_handoff_result(binding, &hello, &result)?;
        }
        Ok(hello)
    }

    /// Ask the Go supervisor for the one recovery selection and re-verify the
    /// returned private copy. The cached candidate ID is only a hint; the Go
    /// journal decides. This method never reads the journal itself.
    pub fn resolve_manager(&self) -> Result<ManagerRecoverySelection, ManagerError> {
        let router = self.builtin_router.as_ref().ok_or(Code::Unsupported)?;
        let app = self.app_source.as_ref().ok_or(Code::Unsupported)?;
        let mut args = vec![
            "supervise".to_owned(),
            "bootstrap".to_owned(),
            "--source-app".to_owned(),
            app.to_string_lossy().into_owned(),
        ];
        if let Some(cached) = self.cached_candidate_id() {
            args.push("--cached-candidate-id".to_owned());
            args.push(cached);
        }
        args.push("--resolve-manager".to_owned());
        validate_executable(router)?;
        self.guard_context()?;
        #[cfg(debug_assertions)]
        let raw = if let Some(guard) = &self.lifecycle {
            guard
                .run_fixture_selection(router, &args)
                .map_err(ManagerError::from)?
        } else {
            self.prepare_legacy_migration()?;
            run_bounded(router, &args, &self.home).map_err(ManagerError::from)?
        };
        #[cfg(not(debug_assertions))]
        let raw = {
            self.prepare_legacy_migration()?;
            run_bounded(router, &args, &self.home).map_err(ManagerError::from)?
        };
        let selection = decode_manager_recovery(&raw)?;
        self.validate_selection(&selection)?;
        if let Ok(mut cache) = self.candidate.lock() {
            *cache = Some(selection.candidate.clone());
        }
        Ok(selection)
    }

    /// Before the Go owner is asked to migrate, require the shared read-only Go
    /// preflight proof plus this native metadata guard, and only then ask a
    /// legacy manager to leave through its own orderly exit. The Go side still
    /// performs the only rename, the only stop request and the final validation;
    /// the migration repeats every preflight check itself.
    fn prepare_legacy_migration(&self) -> Result<(), ManagerError> {
        // A symlink or non-directory at any of the four fixed names is refused
        // from metadata alone, whether or not a legacy root is pending. A clean
        // install has neither legacy name, so it never runs a subprocess or
        // inspects a lock. Once either legacy root exists, the trusted bundled
        // Go preflight classifies the whole layout with pinned paths; the
        // migration repeats every check.
        let legacy_present = migration_root_exists(&crate::paths::legacy_data_root(&self.home))?
            || migration_root_exists(&crate::paths::legacy_logs_root(&self.home))?;
        migration_root_exists(&crate::paths::data_root(&self.home))?;
        migration_root_exists(&crate::paths::logs_root(&self.home))?;
        if !legacy_present {
            return Ok(());
        }
        let router = self.builtin_router.as_ref().ok_or(Code::Unsupported)?;
        let proof = go_migration_preflight(router, &self.home)?;
        if proof.action == PreflightAction::None {
            return Ok(());
        }
        retire_legacy_manager(&self.home)
    }

    /// Re-verify the selected private copy, manifest digest, formats and manager
    /// eligibility before any spawn. A handoff binding must describe exactly
    /// this candidate build and the manifest bytes on disk now.
    pub fn validate_selection(
        &self,
        selection: &ManagerRecoverySelection,
    ) -> Result<(), ManagerError> {
        match selection.validate() {
            Ok(()) => {}
            Err(error) => return Err(bind_selection_error(error, selection)),
        }
        if self.paths.validate().is_err() {
            return Err(bind_selection_error(Code::Unsupported.into(), selection));
        }
        let candidate = &selection.candidate;
        let version_dir = self.paths.versions.join(&candidate.candidate_id);
        let expected_core = match crate::paths::core_executable_path(&version_dir) {
            Ok(path) => path,
            Err(code) => return Err(bind_selection_error(code.into(), selection)),
        };
        if candidate.path != expected_core
            || candidate.manifest_path != version_dir.join("runtime-manifest.json")
        {
            return Err(bind_selection_error(Code::Protocol.into(), selection));
        }
        if let Err(code) = self.validate_candidate(candidate) {
            return Err(bind_selection_error(code.into(), selection));
        }
        let manifest = match self.read_manifest(candidate) {
            Ok(value) => value,
            Err(code) => return Err(bind_selection_error(code.into(), selection)),
        };
        if manifest.build != candidate.build
            || manifest.formats != candidate.formats
            || manifest.auto_eligible != candidate.auto_eligible
            || manifest.schema_version != 1
            || !candidate.build.official()
            || !candidate.auto_eligible
            || manifest.manager_ipc.major != 1
        {
            return Err(bind_selection_error(Code::Unsupported.into(), selection));
        }
        let manifest_digest = match read_private_bounded(&candidate.manifest_path, 64 * 1024) {
            Ok(raw) => sha256_reader(raw.as_slice()).map_err(|_| Code::Io)?,
            Err(code) => return Err(bind_selection_error(code.into(), selection)),
        };
        if let Some(binding) = &selection.handoff {
            if !manifest.supports_activate()
                || !manifest.supports(super::CAPABILITY_MANAGER_HANDOFF_CLAIM_V1)
                || !manifest.supports(super::CAPABILITY_MANAGER_OPERATION_RESULT_V1)
            {
                return Err(bind_selection_error(Code::Unsupported.into(), selection));
            }
            if binding.successor_build != candidate.build
                || binding.manifest_sha256 != manifest_digest
            {
                return Err(bind_selection_error(Code::Protocol.into(), selection));
            }
        }
        Ok(())
    }

    /// The one spawn hook. The complete validated selection is consumed; there
    /// is no path-only spawn entry left.
    pub fn spawn_selection(
        &self,
        selection: &ManagerRecoverySelection,
    ) -> Result<(), ManagerError> {
        self.validate_selection(selection)?;
        (self.spawner)(selection).map_err(|error| bind_selection_error(error, selection))
    }

    pub fn operation_result(&self, id: &OperationId) -> Result<OperationResult, ManagerError> {
        self.require_coordination_capabilities(Method::OperationResult.as_str(), Some(id))?;
        let query = OperationId::random()?;
        let request = Request::operation_result(query, id.clone());
        match self.client.call(&request) {
            Err(code) => Err(ManagerError::uncertain(code, id.clone())),
            Ok(reply) => {
                if reply.error.is_some() {
                    return Err(bind_operation_error(ManagerError::from_reply(&reply), id));
                }
                match reply.result {
                    Some(ReplyResult::OperationResult(value))
                        if &value.operation_id == id && value.validate().is_ok() =>
                    {
                        Ok(value)
                    }
                    _ => Err(bind_operation_error(ManagerError::new(Code::Protocol), id)),
                }
            }
        }
    }

    /// A readiness gate before every new register/handoff/query frame. The
    /// current hello is read anew each time, so a reconnect invalidates it. A
    /// missing token is Unsupported; this never probes a new method and never
    /// replaces a live manager.
    pub fn require_coordination_capabilities(
        &self,
        method: &str,
        operation_id: Option<&OperationId>,
    ) -> Result<super::HelloResult, ManagerError> {
        let hello =
            self.hello()
                .map_err(ManagerError::from)
                .map_err(|error| match operation_id {
                    Some(id) => bind_operation_error(error, id),
                    None => error,
                })?;
        let required: &[&str] = match method {
            value if value == Method::RegisterCustom.as_str() => &[
                super::CAPABILITY_MANAGER_OWNED_CUSTOM_V1,
                super::CAPABILITY_MANAGER_OPERATION_RESULT_V1,
            ],
            value if value == Method::HandoffManagerV2.as_str() => &[
                super::CAPABILITY_MANAGER_HANDOFF_CLAIM_V1,
                super::CAPABILITY_MANAGER_OPERATION_RESULT_V1,
            ],
            value if value == Method::OperationResult.as_str() => {
                &[super::CAPABILITY_MANAGER_OPERATION_RESULT_V1]
            }
            _ => &[],
        };
        if required
            .iter()
            .any(|capability| !hello.supports(capability))
        {
            return Err(match operation_id {
                Some(id) => bind_operation_error(Code::Unsupported.into(), id),
                None => Code::Unsupported.into(),
            });
        }
        Ok(hello)
    }

    pub fn wait_hello(
        &self,
        timeout: Duration,
        operation_id: Option<&OperationId>,
    ) -> Result<super::HelloResult, ManagerError> {
        let deadline = Instant::now() + timeout;
        loop {
            match self.hello() {
                Ok(hello) => return Ok(hello),
                Err(Code::ConnectFailed | Code::Timeout) => {}
                Err(code) => return Err(bound_code(code, operation_id)),
            }
            if Instant::now() >= deadline {
                return Err(bound_code(Code::ConnectFailed, operation_id));
            }
            std::thread::sleep(Duration::from_millis(50));
        }
    }

    /// The bounded handoff wait after an accepted v2 command. The predecessor
    /// may close admission and answer `io` for a heartbeat hello while it is
    /// being replaced; that single known shutdown code is retried until the
    /// existing deadline. Any malformed response stays fatal.
    fn wait_hello_after_accept(
        &self,
        timeout: Duration,
        operation_id: &OperationId,
    ) -> Result<super::HelloResult, ManagerError> {
        let deadline = Instant::now() + timeout;
        loop {
            match self.hello() {
                Ok(hello) => return Ok(hello),
                Err(Code::ConnectFailed | Code::Timeout | Code::Io) => {}
                Err(code) => return Err(bound_code(code, Some(operation_id))),
            }
            if Instant::now() >= deadline {
                return Err(bound_code(Code::ConnectFailed, Some(operation_id)));
            }
            std::thread::sleep(Duration::from_millis(50));
        }
    }

    /// Confirm the frozen handoff operation reached `completed` with exactly the
    /// original ID and binding. Any mismatch reports the original ID.
    pub fn verify_handoff_result(
        &self,
        binding: &HandoffBinding,
        hello: &super::HelloResult,
        result: &OperationResult,
    ) -> Result<(), ManagerError> {
        self.verify_handoff_result_for(binding, hello, result, None)
    }

    /// The one verification body. `origin` is the exact request this GUI
    /// submitted when it still owns it (fresh handoff); a recovery caller has
    /// no retained request and relies on the canonical reconstruction instead.
    fn verify_handoff_result_for(
        &self,
        binding: &HandoffBinding,
        hello: &super::HelloResult,
        result: &OperationResult,
        origin: Option<(&str, &Revision)>,
    ) -> Result<(), ManagerError> {
        let fail = |code| bind_operation_error(ManagerError::new(code), &binding.operation_id);
        if !hello.supports(super::CAPABILITY_MANAGER_HANDOFF_CLAIM_V1)
            || !hello.supports(super::CAPABILITY_MANAGER_OPERATION_RESULT_V1)
        {
            return Err(fail(Code::Unsupported));
        }
        if hello.manager_build != binding.successor_build || hello.manager_ipc.major != 1 {
            return Err(fail(Code::CoreIdentityMismatch));
        }
        if result.operation_id != binding.operation_id {
            return Err(fail(Code::Protocol));
        }
        let Some(record) = &result.record else {
            return Err(fail(Code::Timeout));
        };
        let CoordinationBinding::Handoff(stored) = &record.binding else {
            return Err(fail(Code::Protocol));
        };
        if record.method != Method::HandoffManagerV2.as_str()
            || record.state != STATE_COMPLETED
            || record.result_code != super::coordination::RESULT_HANDOFF_COMPLETED
            || record.completed_revision.is_none()
            || record.request_digest != binding.request_digest
            || record.accepted_revision != binding.accepted_revision
            || stored.successor_build != binding.successor_build
            || stored.manifest_sha256 != binding.manifest_sha256
        {
            return Err(fail(Code::Protocol));
        }
        // The frozen digest must still describe a canonical v2 handoff request:
        // the record's own expected revision and candidate payload rebuilt with
        // the frozen operation ID and successor build. A record that keeps a
        // matching digest while its expected revision or candidate contradicts
        // the original request necessarily rebuilds a different request.
        let canonical = super::Request::handoff_manager_v2(
            binding.operation_id.clone(),
            record.expected_revision.clone(),
            super::coordination::HandoffManagerV2Payload {
                candidate_id: stored.candidate_id.clone(),
                successor_build: binding.successor_build.clone(),
            },
        )
        .map_err(|_| fail(Code::Protocol))?;
        if canonical
            .coordination_digest()
            .map_err(|_| fail(Code::Protocol))?
            != binding.request_digest
        {
            return Err(fail(Code::Protocol));
        }
        if let Some((candidate_id, expected)) = origin {
            if stored.candidate_id != candidate_id || &record.expected_revision != expected {
                return Err(fail(Code::Protocol));
            }
        }
        Ok(())
    }

    fn wait_handoff_result(
        &self,
        binding: &HandoffBinding,
        timeout: Duration,
    ) -> Result<OperationResult, ManagerError> {
        let deadline = Instant::now() + timeout;
        loop {
            match self.operation_result(&binding.operation_id) {
                Ok(result) => {
                    if result.record.as_ref().is_some_and(|record| {
                        matches!(record.state.as_str(), STATE_COMPLETED | STATE_FAILED)
                    }) {
                        return Ok(result);
                    }
                }
                Err(error)
                    if matches!(error.code, Code::ConnectFailed | Code::Timeout | Code::Io) => {}
                Err(error) => return Err(error),
            }
            if Instant::now() >= deadline {
                return Err(bind_operation_error(
                    ManagerError::new(Code::Timeout),
                    &binding.operation_id,
                ));
            }
            std::thread::sleep(Duration::from_millis(50));
        }
    }

    /// Metadata captured at Runtime construction; this never reopens the source.
    pub fn app_source(&self) -> Option<&Path> {
        self.app_source.as_deref()
    }

    /// Identify the App build actually shipped beside this GUI. A manager
    /// candidate is reusable only when it is exactly this build; any other
    /// prepared candidate stays for diagnostics and a fresh one is staged.
    pub fn current_app_build(&self) -> Result<super::Build, Code> {
        self.guard_context()?;
        #[cfg(debug_assertions)]
        if let Some(guard) = &self.lifecycle {
            guard.binary(&guard.router(), &guard.router_hash(), true)?;
        }
        let app = self.app_source.as_ref().ok_or(Code::Unsupported)?;
        let contract_raw = read_app_bounded(
            &app.join("Contents/Resources/core-runtime-contract.json"),
            256 * 1024,
        )
        .map_err(|_| Code::Unsupported)?;
        let contract: serde_json::Value =
            serde_json::from_slice(&contract_raw).map_err(|_| Code::Unsupported)?;
        let schema = contract
            .get("schema_version")
            .and_then(serde_json::Value::as_u64)
            .ok_or(Code::Unsupported)?;
        let version = contract
            .get("version")
            .and_then(serde_json::Value::as_str)
            .ok_or(Code::Unsupported)?;
        let commit = contract
            .get("commit")
            .and_then(serde_json::Value::as_str)
            .ok_or(Code::Unsupported)?;
        let code_sha256 = contract
            .get("code_sha256")
            .and_then(serde_json::Value::as_str)
            .ok_or(Code::Unsupported)?;
        if schema != 1 {
            return Err(Code::Unsupported);
        }
        let router = app
            .join("Contents/MacOS")
            .join(crate::paths::CORE_EXECUTABLE_NAME);
        validate_executable(&router)?;
        let mut file = open_private_read(&router)?;
        let binary_sha256 = sha256_reader(&mut file).map_err(|_| Code::Io)?;
        let build = super::Build {
            version: version.to_owned(),
            commit: commit.to_owned(),
            code_sha256: code_sha256.to_owned(),
            binary_sha256: binary_sha256.clone(),
            build_id: format!("{commit}-{binary_sha256}"),
        };
        build.validate()?;
        Ok(build)
    }

    pub fn prepare_candidate(
        &self,
        expected: Option<&Revision>,
    ) -> Result<PreparedCandidate, ManagerError> {
        let status = self.status().map_err(ManagerError::from)?;
        if let Some(expected) = expected {
            if expected != &status.revision {
                return Err(ManagerError {
                    code: Code::RevisionConflict,
                    current_status: Some(Box::new(status)),
                    request_id: None,
                    frozen_reply: None,
                });
            }
        }
        if let Some(prepared) = self.reusable_candidate(&status) {
            self.ensure_guard_attachment(&prepared.status);
            return Ok(prepared);
        }
        if status.active_transaction() {
            return Err(Code::TransactionBusy.into());
        }
        let expected_build = self.current_app_build().map_err(ManagerError::from)?;
        let mut revision = expected.cloned().unwrap_or(status.revision.clone());
        // A manager left over from an older App stages with its own (older)
        // release rules and may reject this App. When nothing depends on it,
        // replace it with this App's manager first.
        let mut stale = status.manager_build != expected_build;
        if stale && manager_idle(&status) {
            if let Some(replaced) = self.replace_stale_manager(&status, &expected_build)? {
                if let Some(prepared) = self.reusable_candidate(&replaced) {
                    self.ensure_guard_attachment(&prepared.status);
                    return Ok(prepared);
                }
                if replaced.active_transaction() {
                    return Err(Code::TransactionBusy.into());
                }
                revision = replaced.revision;
                stale = false;
            }
        }
        let app = self
            .app_source
            .as_ref()
            .ok_or(Code::Unsupported)
            .map_err(ManagerError::from)?;
        let request = Request::prepare_candidate(
            OperationId::random().map_err(ManagerError::from)?,
            revision,
            app.to_string_lossy().into_owned(),
        );
        let accepted = self.accept(&request)?;
        let id = accepted.operation_id.clone();
        let status = self
            .wait_command(id.clone(), Duration::from_secs(60), |status| {
                status
                    .candidate
                    .as_ref()
                    .is_some_and(|candidate| candidate.build == expected_build)
            })
            .map_err(|error| {
                // An older manager that could not be replaced (a Core or an
                // operation still depends on it) rejected this App with its
                // own staging rules. The actionable step is to free it.
                if stale && stage_rejection(error.code) {
                    ManagerError {
                        code: Code::ManagerOutdated,
                        current_status: None,
                        request_id: Some(id.clone()),
                        frozen_reply: None,
                    }
                } else {
                    error
                }
            })?;
        let candidate_id = status
            .candidate
            .as_ref()
            .filter(|candidate| candidate.build == expected_build)
            .map(|candidate| candidate.candidate_id.clone())
            .ok_or_else(|| bind_operation_error(ManagerError::new(Code::Protocol), &id))?;
        self.ensure_guard_attachment(&status);
        Ok(PreparedCandidate {
            candidate_id,
            status,
        })
    }

    /// Best-effort candidate-bound repair for a Core staged by an older
    /// updater. Invoke only the re-verified staged copy; it authenticates the
    /// supplying App and attaches the pair without a manager lock or selection.
    fn ensure_guard_attachment(&self, status: &ManagerStatus) {
        #[cfg(debug_assertions)]
        if self.lifecycle.is_some() {
            return;
        }
        let Some(app) = self.app_source.as_ref() else {
            return;
        };
        let Some(prepared) = status.candidate.as_ref() else {
            return;
        };
        let Ok(current) = self.current_app_build() else {
            return;
        };
        if prepared.build != current || !current.official() {
            return;
        }
        let Ok(candidate) = self.candidate_for_id(Some(&prepared.candidate_id)) else {
            return;
        };
        if candidate.build != current || !candidate.auto_eligible {
            return;
        }
        let version_dir = self.paths.versions.join(&candidate.candidate_id);
        // Existing attachments are never repaired in place. The candidate
        // will independently reject a malformed one when resolving ORT.
        if !matches!(fs::symlink_metadata(version_dir.join("guard-ort-v1")),
            Err(err) if err.kind() == std::io::ErrorKind::NotFound)
        {
            return;
        }
        let args = vec![
            "supervise".to_owned(),
            "ensure-guard".to_owned(),
            "--source-app".to_owned(),
            app.to_string_lossy().into_owned(),
            "--version-dir".to_owned(),
            version_dir.to_string_lossy().into_owned(),
        ];
        let _ = run_bounded(&candidate.path, &args, &self.home)
            .and_then(|raw| decode_ensure_guard(&raw));
    }

    fn reusable_candidate(&self, status: &ManagerStatus) -> Option<PreparedCandidate> {
        let candidate = status.candidate.as_ref()?;
        self.current_app_build()
            .is_ok_and(|build| build == candidate.build)
            .then(|| PreparedCandidate {
                candidate_id: candidate.candidate_id.clone(),
                status: status.clone(),
            })
    }

    /// Retire an idle manager whose build is not this App's and start this
    /// App's manager through the ordinary cold path. `Ok(None)` means the
    /// resident manager could not be identified and was left untouched. After
    /// a signal there is no fallback: the old manager must have exited and the
    /// successor must be exactly this App's build.
    fn replace_stale_manager(
        &self,
        status: &ManagerStatus,
        app_build: &super::Build,
    ) -> Result<Option<ManagerStatus>, ManagerError> {
        if (self.retire)(&status.manager_build).is_err() {
            return Ok(None);
        }
        self.wait_manager_exit(MANAGER_EXIT_TIMEOUT)?;
        // A cached ID would only be a hint for the old build; the cold path
        // must stage this App instead.
        if let Ok(mut cache) = self.candidate.lock() {
            *cache = None;
        }
        let hello = self.ensure_started()?;
        if &hello.manager_build != app_build {
            return Err(Code::CoreIdentityMismatch.into());
        }
        let replaced = self.status().map_err(ManagerError::from)?;
        if &replaced.manager_build != app_build {
            return Err(Code::CoreIdentityMismatch.into());
        }
        if replaced.launch_target != status.launch_target || replaced.protected_running() {
            return Err(ManagerError {
                code: Code::RevisionConflict,
                current_status: Some(Box::new(replaced)),
                request_id: None,
                frozen_reply: None,
            });
        }
        Ok(Some(replaced))
    }

    /// Wait until the signalled manager removed its endpoint and released
    /// manager.lock, so the cold path never races the exiting owner.
    fn wait_manager_exit(&self, timeout: Duration) -> Result<(), ManagerError> {
        let deadline = Instant::now() + timeout;
        loop {
            if matches!(self.hello(), Err(Code::ConnectFailed))
                && !manager_lock_held(&self.paths.lock)?
            {
                return Ok(());
            }
            if Instant::now() >= deadline {
                return Err(Code::Timeout.into());
            }
            std::thread::sleep(Duration::from_millis(50));
        }
    }

    /// Register an explicit custom router through the running manager. The
    /// manager owns staging from a private native snapshot, returns one
    /// operation ID for both the register and its result query, and is the only
    /// owner that decides completion. The caller's captured authority revision
    /// is mandatory and never rebased.
    pub fn register_custom(
        &self,
        router_path: &str,
        settings_revision: Revision,
        expected: &Revision,
    ) -> Result<RegisteredCandidate, ManagerError> {
        if !super::bounded_text(router_path, 4096)
            || !std::path::Path::new(router_path).is_absolute()
        {
            return Err(Code::InvalidRequest.into());
        }
        self.require_coordination_capabilities(Method::RegisterCustom.as_str(), None)?;
        let status = self.status().map_err(ManagerError::from)?;
        if &status.revision != expected {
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
        let id = OperationId::random().map_err(ManagerError::from)?;
        let (snapshot_path, snapshot_sha256) =
            self.write_custom_snapshot(&id, router_path, &settings_revision)?;
        let payload = super::coordination::RegisterCustomPayload {
            snapshot_ref: id.clone(),
            snapshot_sha256,
            settings_revision: settings_revision.clone(),
        };
        let request = match Request::register_custom(id.clone(), expected.clone(), payload.clone())
        {
            Ok(request) => request,
            Err(code) => {
                let _ = fs::remove_file(&snapshot_path);
                return Err(code.into());
            }
        };
        let digest = request.coordination_digest().map_err(ManagerError::from)?;
        let reply = self.client.call(&request);
        // The manager reads the fixed private snapshot before it acknowledges;
        // once the call returns this GUI copy is no longer needed.
        let _ = fs::remove_file(&snapshot_path);
        let reply = reply.map_err(|code| ManagerError::uncertain(code, id.clone()))?;
        if reply.error.is_some() {
            return Err(ManagerError::from_reply(&reply));
        }
        let accepted = match reply.result {
            Some(ReplyResult::Accepted(value))
                if value.operation_id == id && value.kind == "accepted" =>
            {
                value
            }
            _ => return Err(bind_operation_error(ManagerError::new(Code::Protocol), &id)),
        };
        let record = self.wait_coordination_record(&id, &digest, COORDINATION_TIMEOUT)?;
        let fail = || bind_operation_error(ManagerError::new(Code::Protocol), &id);
        if record.method != Method::RegisterCustom.as_str()
            || record.request_digest != digest
            || record.expected_revision != *expected
            || record.accepted_revision != accepted.accepted_revision
            || record.state != STATE_COMPLETED
            || record.result_code != RESULT_CUSTOM_REGISTERED
        {
            return Err(fail());
        }
        let CoordinationBinding::Custom(binding) = &record.binding else {
            return Err(fail());
        };
        if binding.kind != "custom"
            || binding.snapshot_ref != id
            || binding.snapshot_sha256 != payload.snapshot_sha256
            || binding.settings_revision != payload.settings_revision
        {
            return Err(fail());
        }
        let Some(result_candidate) = record.candidate else {
            return Err(fail());
        };
        let Some(completed_revision) = record.completed_revision else {
            return Err(fail());
        };
        let candidate = self
            .candidate_for_id(Some(&result_candidate.candidate_id))
            .map_err(|error| bind_operation_error(error, &id))?;
        if candidate.candidate_id != result_candidate.candidate_id
            || candidate.build != result_candidate.build
            || candidate.formats != result_candidate.formats
            || candidate.auto_eligible != result_candidate.auto_eligible
        {
            return Err(fail());
        }
        Ok(RegisteredCandidate {
            candidate,
            operation_id: id,
            completed_revision,
            settings_revision,
        })
    }

    fn write_custom_snapshot(
        &self,
        id: &OperationId,
        router_path: &str,
        settings_revision: &Revision,
    ) -> Result<(PathBuf, String), ManagerError> {
        let dir = self.paths.root.join("custom-snapshots");
        match fs::create_dir(&dir) {
            Ok(()) => fs::set_permissions(&dir, fs::Permissions::from_mode(0o700))
                .map_err(|_| ManagerError::from(Code::Io))?,
            Err(error) if error.kind() == std::io::ErrorKind::AlreadyExists => {
                verify_private_dir(&dir).map_err(ManagerError::from)?;
            }
            Err(_) => return Err(Code::Io.into()),
        }
        let path = dir.join(format!("{id}.json"));
        let raw = serde_json::to_vec(&serde_json::json!({
            "schema_version": 1,
            "revision": settings_revision.as_str(),
            "router_path": router_path
        }))
        .map_err(|_| ManagerError::from(Code::Protocol))?;
        let digest = sha256_reader(raw.as_slice()).map_err(|_| ManagerError::from(Code::Io))?;
        let mut file = OpenOptions::new()
            .write(true)
            .create_new(true)
            .mode(0o600)
            .custom_flags(libc::O_NOFOLLOW)
            .open(&path)
            .map_err(|_| ManagerError::from(Code::Io))?;
        if file.write_all(&raw).and_then(|_| file.sync_all()).is_err() {
            let _ = fs::remove_file(&path);
            return Err(Code::Io.into());
        }
        Ok((path, digest))
    }

    fn wait_coordination_record(
        &self,
        id: &OperationId,
        digest: &str,
        timeout: Duration,
    ) -> Result<CoordinationResult, ManagerError> {
        let deadline = Instant::now() + timeout;
        loop {
            let result = self.operation_result(id)?;
            if let Some(record) = &result.record {
                if record.request_digest != digest {
                    return Err(bind_operation_error(ManagerError::new(Code::Protocol), id));
                }
                if record.state == STATE_FAILED {
                    return Err(bind_operation_error(
                        ManagerError::new(code_from_manager(&record.result_code)),
                        id,
                    ));
                }
                if record.state == STATE_COMPLETED {
                    return Ok(record.clone());
                }
            }
            if Instant::now() >= deadline {
                return Err(bind_operation_error(ManagerError::new(Code::Timeout), id));
            }
            std::thread::sleep(Duration::from_millis(50));
        }
    }

    /// Submit one v2 handoff for an already verified successor. The predecessor
    /// manager owns the successor spawn; this GUI only confirms the frozen
    /// operation completed and the successor hello has the exact build.
    // Retain the protected native convenience API even while identified GUI
    // actions use the supplied-ID entry below.
    #[cfg_attr(not(test), allow(dead_code))]
    pub fn handoff_and_restart(
        &self,
        candidate_id: &str,
        expected: Option<&Revision>,
    ) -> Result<(super::CommandAccepted, ManagerStatus), ManagerError> {
        self.handoff_and_restart_with_id(candidate_id, expected, OperationId::random()?)
    }

    pub fn handoff_and_restart_with_id(
        &self,
        candidate_id: &str,
        expected: Option<&Revision>,
        id: OperationId,
    ) -> Result<(super::CommandAccepted, ManagerStatus), ManagerError> {
        let candidate = self.candidate_for_id(Some(candidate_id))?;
        let manifest = self.read_manifest(&candidate)?;
        if !manifest.supports_activate()
            || manifest.manager_ipc.major != 1
            || !manifest.supports(super::CAPABILITY_MANAGER_HANDOFF_CLAIM_V1)
            || !manifest.supports(super::CAPABILITY_MANAGER_OPERATION_RESULT_V1)
        {
            return Err(Code::Unsupported.into());
        }
        let status = self.status().map_err(ManagerError::from)?;
        if expected.is_some_and(|expected| expected != &status.revision) {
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
        self.require_coordination_capabilities(Method::HandoffManagerV2.as_str(), Some(&id))?;
        let manifest_sha256 = self.manifest_digest(&candidate)?;
        let request = Request::handoff_manager_v2(
            id.clone(),
            status.revision.clone(),
            super::coordination::HandoffManagerV2Payload {
                candidate_id: candidate.candidate_id.clone(),
                successor_build: candidate.build.clone(),
            },
        )
        .map_err(ManagerError::from)?;
        let digest = request.coordination_digest().map_err(ManagerError::from)?;
        let accepted = self.accept(&request)?;
        let hello = self.wait_hello_after_accept(HANDOFF_TIMEOUT, &id)?;
        if hello.manager_build != candidate.build || hello.manager_ipc.major != 1 {
            return Err(bind_operation_error(
                ManagerError::new(Code::CoreIdentityMismatch),
                &id,
            ));
        }
        let binding = HandoffBinding {
            operation_id: id.clone(),
            request_digest: digest,
            accepted_revision: accepted.accepted_revision.clone(),
            successor_build: candidate.build.clone(),
            manifest_sha256,
        };
        let result = self.wait_handoff_result(&binding, HANDOFF_TIMEOUT)?;
        // This GUI still owns the exact submitted request, so the completion
        // must also match its candidate and pre-submit revision directly.
        self.verify_handoff_result_for(
            &binding,
            &hello,
            &result,
            Some((candidate.candidate_id.as_str(), &status.revision)),
        )?;
        let status = self
            .status()
            .map_err(ManagerError::from)
            .map_err(|error| bind_operation_error(error, &id))?;
        Ok((accepted, status))
    }

    fn manifest_digest(&self, candidate: &Candidate) -> Result<String, ManagerError> {
        let raw = read_private_bounded(&candidate.manifest_path, 64 * 1024)
            .map_err(ManagerError::from)?;
        sha256_reader(raw.as_slice()).map_err(|_| ManagerError::from(Code::Io))
    }

    fn accept(&self, request: &Request) -> Result<super::CommandAccepted, ManagerError> {
        let reply = self
            .client
            .call(request)
            .map_err(|code| ManagerError::uncertain(code, request.id.clone()))?;
        if reply.error.is_some() {
            return Err(ManagerError::from_reply(&reply));
        }
        match reply.result {
            // The ACK must name the exact submitted operation. A valid but
            // different inner ID belongs to some other operation: polling it
            // would adopt an unrelated completion, so the shared acceptance
            // owner rejects it bound to the submitted ID.
            Some(ReplyResult::Accepted(value)) if value.operation_id == request.id => Ok(value),
            // The frame was sent; a malformed or mismatched ACK cannot be
            // treated as never accepted. Keep the original ID so only that
            // receipt is queried.
            _ => Err(ManagerError::uncertain(Code::Protocol, request.id.clone())),
        }
    }

    fn wait_command(
        &self,
        id: OperationId,
        timeout: Duration,
        predicate: impl Fn(&ManagerStatus) -> bool,
    ) -> Result<ManagerStatus, ManagerError> {
        let deadline = Instant::now() + timeout;
        loop {
            let status = self
                .status()
                .map_err(ManagerError::from)
                .map_err(|error| bind_operation_error(error, &id))?;
            if let Some(receipt) = status.receipt(&id) {
                if receipt.state == "failed" {
                    return Err(ManagerError {
                        code: code_from_manager(&receipt.result_code),
                        current_status: None,
                        request_id: Some(id),
                        frozen_reply: None,
                    });
                }
                if receipt.terminal() && predicate(&status) {
                    return Ok(status);
                }
            }
            if Instant::now() >= deadline {
                return Err(ManagerError::uncertain(Code::Timeout, id));
            }
            std::thread::sleep(Duration::from_millis(100));
        }
    }

    pub fn validate_candidate(&self, candidate: &Candidate) -> Result<(), Code> {
        self.guard_context()?;
        candidate.validate_layout()?;
        let version_dir = self.paths.versions.join(&candidate.candidate_id);
        let expected_core = crate::paths::core_executable_path(&version_dir)?;
        if self.paths.validate().is_err()
            || candidate.build.build_id != candidate.candidate_id
            || candidate.build.validate().is_err()
            || candidate.formats.validate().is_err()
            || candidate.path != expected_core
            || candidate.manifest_path != version_dir.join("runtime-manifest.json")
        {
            return Err(Code::Protocol);
        }
        verify_private_dir(&self.paths.root)?;
        verify_private_dir(&self.paths.versions)?;
        verify_private_dir(&version_dir)?;
        let manifest = self.read_manifest(candidate)?;
        if manifest.build != candidate.build
            || manifest.formats != candidate.formats
            || manifest.auto_eligible != candidate.auto_eligible
            || manifest.schema_version != 1
        {
            return Err(Code::Protocol);
        }
        validate_private_executable(&candidate.path)?;
        let mut binary = open_private_read(&candidate.path)?;
        let digest = sha256_reader(&mut binary).map_err(|_| Code::Io)?;
        if digest != candidate.build.binary_sha256 {
            return Err(Code::Protocol);
        }
        Ok(())
    }

    fn read_manifest(&self, candidate: &Candidate) -> Result<ManifestView, Code> {
        self.guard_context()?;
        let raw = read_private_bounded(&candidate.manifest_path, 64 * 1024)?;
        let value: serde_json::Value = serde_json::from_slice(&raw).map_err(|_| Code::Protocol)?;
        #[cfg(debug_assertions)]
        let value = if let Some(guard) = &self.lifecycle {
            guard.unwrap_manifest(&raw, &candidate.path)?
        } else {
            value
        };
        let object = value.as_object().ok_or(Code::Protocol)?;
        let schema_version = object
            .get("schema_version")
            .and_then(serde_json::Value::as_u64)
            .ok_or(Code::Protocol)?;
        let build: super::Build =
            serde_json::from_value(object.get("build").cloned().ok_or(Code::Protocol)?)
                .map_err(|_| Code::Protocol)?;
        let formats: FormatSet =
            serde_json::from_value(object.get("formats").cloned().ok_or(Code::Protocol)?)
                .map_err(|_| Code::Protocol)?;
        formats.validate()?;
        let auto_eligible = object
            .get("auto_eligible")
            .and_then(serde_json::Value::as_bool)
            .ok_or(Code::Protocol)?;
        let manager_ipc: super::ManagerIpc =
            serde_json::from_value(object.get("manager_ipc").cloned().ok_or(Code::Protocol)?)
                .map_err(|_| Code::Protocol)?;
        let capabilities = object
            .get("capabilities")
            .and_then(serde_json::Value::as_array)
            .ok_or(Code::Protocol)?
            .iter()
            .map(|value| {
                value
                    .as_str()
                    .filter(|value| super::format_id(value))
                    .map(str::to_owned)
                    .ok_or(Code::Protocol)
            })
            .collect::<Result<Vec<_>, _>>()?;
        Ok(ManifestView {
            schema_version,
            build,
            formats,
            auto_eligible,
            manager_ipc,
            capabilities,
        })
    }

    pub fn candidate_for_id(&self, candidate_id: Option<&str>) -> Result<Candidate, ManagerError> {
        self.guard_context()?;
        let id = candidate_id.ok_or(Code::InvalidRequest)?;
        if !code_token(id) {
            return Err(Code::InvalidRequest.into());
        }
        let dir = self.paths.versions.join(id);
        let path = crate::paths::core_executable_path(&dir)?;
        let manifest_path = dir.join("runtime-manifest.json");
        let manifest = self.read_manifest(&Candidate {
            candidate_id: id.to_owned(),
            path: path.clone(),
            manifest_path: manifest_path.clone(),
            build: super::Build {
                version: String::new(),
                commit: String::new(),
                code_sha256: String::new(),
                binary_sha256: String::new(),
                build_id: id.to_owned(),
            },
            formats: FormatSet {
                config_toml: String::new(),
                router_json: String::new(),
                credentials: String::new(),
                session_binding: String::new(),
                migration_ledger_sha256: "0".repeat(64),
            },
            auto_eligible: false,
            settings_revision: None,
        })?;
        let candidate = Candidate {
            candidate_id: id.to_owned(),
            path,
            manifest_path,
            build: manifest.build,
            formats: manifest.formats,
            auto_eligible: manifest.auto_eligible,
            settings_revision: None,
        };
        self.validate_candidate(&candidate)
            .map_err(ManagerError::from)?;
        Ok(candidate)
    }

    pub fn configure_target_confirmed(
        &self,
        revision: Revision,
        target: super::LaunchTarget,
    ) -> Result<ManagerStatus, ManagerError> {
        self.configure_target_confirmed_for(revision, target, None)
    }

    pub fn configure_target_confirmed_for(
        &self,
        revision: Revision,
        target: super::LaunchTarget,
        expected_core: Option<super::Identity>,
    ) -> Result<ManagerStatus, ManagerError> {
        let id = OperationId::random().map_err(ManagerError::from)?;
        let request = Request::configure_target_with_core(
            id.clone(),
            revision,
            target.clone(),
            expected_core,
        )
        .map_err(ManagerError::from)?;
        // Reuse the shared acceptance owner: a non-ACK success result (or an
        // ACK naming a different operation) retains the submitted CONFIGURE ID
        // without replaying the mutation, while a typed manager rejection keeps
        // its frozen reply and current status.
        let accepted = self.accept(&request)?;
        let status = self
            .status()
            .map_err(ManagerError::from)
            .map_err(|error| bind_operation_error(error, &id))?;
        if status.launch_target.as_ref() != Some(&target)
            || status.revision.as_u64() < accepted.accepted_revision.as_u64()
        {
            return Err(ManagerError {
                code: Code::TransactionBusy,
                current_status: Some(Box::new(status)),
                request_id: Some(id),
                frozen_reply: None,
            });
        }
        Ok(status)
    }

    pub fn start_confirmed(
        &self,
        revision: Revision,
        candidate_id: String,
    ) -> Result<ManagerStatus, ManagerError> {
        let id = OperationId::random().map_err(ManagerError::from)?;
        let request = Request::start(id, revision, candidate_id);
        let accepted = self.accept(&request)?;
        let status =
            self.wait_command(accepted.operation_id.clone(), START_CONFIRM_TIMEOUT, |_| {
                true
            })?;
        if !status.core.running() {
            return Err(bind_operation_error(
                ManagerError::new(Code::CoreIdentityUnverified),
                &accepted.operation_id,
            ));
        }
        Ok(status)
    }

    pub fn run_tool_confirmed(
        &self,
        revision: Revision,
        kind: &str,
        candidate_id: String,
    ) -> Result<ManagerStatus, ManagerError> {
        let id = OperationId::random().map_err(ManagerError::from)?;
        let request = Request::run_tool(id, revision, kind.to_owned(), candidate_id)?;
        self.accept(&request)?;
        self.wait_command(request.id.clone(), Duration::from_secs(30), |_| true)
    }
}

#[derive(Clone, Debug)]
struct ManifestView {
    schema_version: u64,
    build: super::Build,
    formats: FormatSet,
    auto_eligible: bool,
    manager_ipc: super::ManagerIpc,
    capabilities: Vec<String>,
}

impl ManifestView {
    fn supports(&self, capability: &str) -> bool {
        self.capabilities.iter().any(|value| value == capability)
    }

    fn supports_activate(&self) -> bool {
        self.supports(super::CAPABILITY_ACTIVATE)
    }
}

/// Nothing may depend on a manager that is about to be retired: no Core (or
/// uncertain Core), no manual stop or job, and no accepted command still open.
/// `unverified` is never proof of absence: it may be a Core this manager
/// launched and has not claimed yet, so such a manager stays authoritative.
fn manager_idle(status: &ManagerStatus) -> bool {
    !status.protected_running()
        && status.core.state != "unverified"
        && !status.active_transaction()
        && status
            .recent_commands
            .iter()
            .all(|receipt| receipt.terminal())
}

/// Stage/verification refusals a manager reports for a source App.
fn stage_rejection(code: Code) -> bool {
    matches!(
        code,
        Code::RuntimeUnsupported
            | Code::SourceInvalid
            | Code::SourceChanged
            | Code::SignatureInvalid
            | Code::BundleMismatch
            | Code::TeamMismatch
            | Code::ReleaseManifestInvalid
            | Code::AppContractInvalid
            | Code::ExecutableDigestMismatch
            | Code::BinaryDigestMismatch
            | Code::RuntimeIo
            | Code::RuntimeVersionExists
            | Code::CandidateInvalid
    )
}

/// Production retirement: the socket peer must be a process of this user whose
/// executable is exactly the private version copy of `build`, whose runtime
/// manifest records that copy's recomputed digest, and which answers this App's
/// IPC v1 hello with that build. Only then is it sent SIGTERM, which a manager
/// answers with its ordered exit (close admission, join workers, remove its
/// socket, release manager.lock). Core is a separate process group and is not
/// signalled.
fn retire_manager_process(paths: &ManagerPaths, build: &super::Build) -> Result<(), ManagerError> {
    paths.validate().map_err(ManagerError::from)?;
    build.validate().map_err(ManagerError::from)?;
    if !manager_lock_held(&paths.lock).map_err(ManagerError::from)? {
        // A listener without the legacy manager lock is not that service.
        return Err(Code::Unsupported.into());
    }
    let dir = paths.versions.join(&build.build_id);
    let published = crate::paths::core_executable_path(&dir).map_err(ManagerError::from)?;
    let expected =
        fs::canonicalize(&published).map_err(|_| ManagerError::from(Code::Unsupported))?;
    let manifest = verified_private_build(&dir, &published)
        .map_err(|_| ManagerError::from(Code::Unsupported))?;
    if manifest != *build {
        return Err(Code::Unsupported.into());
    }
    let mut stream = connect_until(&paths.socket, Instant::now() + RETIRE_IO_TIMEOUT)
        .map_err(|_| ManagerError::from(Code::Unsupported))?;
    let process = connected_peer(&stream).map_err(|_| ManagerError::from(Code::Unsupported))?;
    if !process_executable_matches(process.pid, &expected)
        .map_err(|_| ManagerError::from(Code::Unsupported))?
    {
        return Err(Code::Unsupported.into());
    }
    verify_manager_hello(&mut stream, build).map_err(|_| ManagerError::from(Code::Unsupported))?;
    drop(stream);
    // Hold the fresh endpoint open until after the signal so the peer cannot be
    // swapped between this final identity proof and SIGTERM.
    let _held = same_manager_peer(&paths.socket, process, &expected)
        .map_err(|_| ManagerError::from(Code::Unsupported))?;
    if unsafe { libc::kill(process.pid, libc::SIGTERM) } != 0 {
        return Err(Code::Io.into());
    }
    Ok(())
}

/// The private version manifest fields needed to tie a running copy back to the
/// build the Go owner published. Unknown fields remain part of the release
/// contract and are not the concern of this retirement check.
#[derive(Deserialize)]
struct PrivateRuntimeManifest {
    schema_version: u64,
    build: super::Build,
}

/// This process incarnation as macOS reports it. The pid alone is reused after
/// exit, so the kernel start time is what distinguishes "still the same peer".
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
struct PeerProcess {
    pid: i32,
    started_sec: u64,
    started_usec: u64,
}

#[cfg(target_os = "macos")]
fn process_identity(pid: i32) -> Result<PeerProcess, Code> {
    let mut info: libc::proc_bsdinfo = unsafe { std::mem::zeroed() };
    let size = std::mem::size_of::<libc::proc_bsdinfo>() as libc::c_int;
    if unsafe {
        libc::proc_pidinfo(
            pid,
            libc::PROC_PIDTBSDINFO,
            0,
            (&mut info as *mut libc::proc_bsdinfo).cast(),
            size,
        )
    } != size
        || info.pbi_pid != pid as u32
        || info.pbi_uid != unsafe { libc::getuid() }
        || info.pbi_start_tvsec == 0
    {
        return Err(Code::Unsupported);
    }
    Ok(PeerProcess {
        pid,
        started_sec: info.pbi_start_tvsec,
        started_usec: info.pbi_start_tvusec,
    })
}

#[cfg(not(target_os = "macos"))]
fn process_identity(_: i32) -> Result<PeerProcess, Code> {
    Err(Code::Unsupported)
}

/// Verify a private version copy against its own manifest: the directory and
/// executable must be private, the manifest must name this directory's build,
/// and the executable's exact bytes must carry the manifest's final digest.
fn verified_private_build(dir: &Path, executable: &Path) -> Result<super::Build, Code> {
    verify_private_dir(dir)?;
    validate_private_executable(executable)?;
    let raw = read_private_bounded(&dir.join("runtime-manifest.json"), RUNTIME_MANIFEST_LIMIT)?;
    let manifest: PrivateRuntimeManifest =
        serde_json::from_slice(&raw).map_err(|_| Code::Protocol)?;
    let name = dir
        .file_name()
        .and_then(|value| value.to_str())
        .ok_or(Code::Protocol)?;
    if manifest.schema_version != 1
        || manifest.build.build_id != name
        || manifest.build.validate().is_err()
    {
        return Err(Code::Protocol);
    }
    let mut file = open_private_read(executable)?;
    let digest = sha256_reader(&mut file).map_err(|_| Code::Io)?;
    if digest != manifest.build.binary_sha256 {
        return Err(Code::Protocol);
    }
    Ok(manifest.build)
}

fn connected_peer(stream: &std::os::unix::net::UnixStream) -> Result<PeerProcess, Code> {
    process_identity(manager_peer_pid(stream)?)
}

/// The kernel-reported executable, resolved for comparison with the private
/// copy the Go owner published. Path spelling may differ (`/var` vs
/// `/private/var`), so both sides are canonical before this check.
fn process_executable_matches(pid: i32, expected: &Path) -> Result<bool, Code> {
    let actual = fs::canonicalize(process_executable(pid)?).map_err(|_| Code::Unsupported)?;
    Ok(actual == expected)
}

/// The manager closes each connection after one reply, and macOS stops
/// reporting `LOCAL_PEERPID` once the peer closes. Re-prove immediately before
/// SIGTERM that the endpoint still terminates in the same process incarnation
/// and private executable, and keep that connection open across the signal.
fn same_manager_peer(
    socket: &Path,
    expected: PeerProcess,
    executable: &Path,
) -> Result<std::os::unix::net::UnixStream, Code> {
    let stream = connect_until(socket, Instant::now() + RETIRE_IO_TIMEOUT)?;
    if connected_peer(&stream)? != expected
        || !process_executable_matches(expected.pid, executable)?
    {
        return Err(Code::Unsupported);
    }
    Ok(stream)
}

/// One bounded hello on the already verified connection. The random request ID
/// must come back unchanged and the authenticated build must be the private
/// manifest's build, not merely a valid-looking build the peer names.
fn verify_manager_hello(
    stream: &mut std::os::unix::net::UnixStream,
    expected: &super::Build,
) -> Result<(), Code> {
    let request = Request::hello(OperationId::random()?);
    let encoded = request.to_bytes()?;
    if encoded.len() > MAX_FRAME_BYTES {
        return Err(Code::TooLarge);
    }
    let deadline = Instant::now() + RETIRE_IO_TIMEOUT;
    let mut frame = (encoded.len() as u32).to_be_bytes().to_vec();
    frame.extend_from_slice(&encoded);
    write_all_until(stream, &frame, deadline)?;
    let mut header = [0u8; 4];
    read_exact_until(stream, &mut header, deadline)?;
    let length = u32::from_be_bytes(header) as usize;
    if length == 0 || length > MAX_FRAME_BYTES {
        return Err(Code::Protocol);
    }
    let mut body = vec![0u8; length];
    read_exact_until(stream, &mut body, deadline)?;
    let reply = decode_reply(&body)?;
    if reply.v != PROTOCOL_VERSION || reply.id != request.id || reply.error.is_some() {
        return Err(Code::Protocol);
    }
    let Some(ReplyResult::Hello(hello)) = reply.result else {
        return Err(Code::Protocol);
    };
    hello.validate()?;
    if hello.manager_build != *expected || hello.manager_ipc.major != 1 {
        return Err(Code::Protocol);
    }
    Ok(())
}

#[cfg(target_os = "macos")]
fn manager_peer_pid(stream: &std::os::unix::net::UnixStream) -> Result<i32, Code> {
    let mut uid = 0;
    let mut gid = 0;
    let mut pid = 0i32;
    let mut size = std::mem::size_of_val(&pid) as libc::socklen_t;
    if unsafe { libc::getpeereid(stream.as_raw_fd(), &mut uid, &mut gid) } != 0
        || uid != unsafe { libc::getuid() }
        || unsafe {
            libc::getsockopt(
                stream.as_raw_fd(),
                0,
                libc::LOCAL_PEERPID,
                (&mut pid as *mut i32).cast(),
                &mut size,
            )
        } != 0
        || size as usize != std::mem::size_of_val(&pid)
        || pid <= 1
        || pid == std::process::id() as i32
    {
        return Err(Code::Unsupported);
    }
    Ok(pid)
}

#[cfg(not(target_os = "macos"))]
fn manager_peer_pid(_: &std::os::unix::net::UnixStream) -> Result<i32, Code> {
    Err(Code::Unsupported)
}

#[cfg(target_os = "macos")]
fn process_executable(pid: i32) -> Result<PathBuf, Code> {
    let mut raw = vec![0u8; 4096];
    let count = unsafe { libc::proc_pidpath(pid, raw.as_mut_ptr().cast(), raw.len() as u32) };
    if count <= 0 || count as usize >= raw.len() {
        return Err(Code::Unsupported);
    }
    let path = std::str::from_utf8(&raw[..count as usize]).map_err(|_| Code::Unsupported)?;
    Ok(PathBuf::from(path))
}

#[cfg(not(target_os = "macos"))]
fn process_executable(_: i32) -> Result<PathBuf, Code> {
    Err(Code::Unsupported)
}

fn bound_code(code: Code, operation_id: Option<&OperationId>) -> ManagerError {
    match operation_id {
        Some(id) => bind_operation_error(ManagerError::new(code), id),
        None => ManagerError::new(code),
    }
}

fn bind_selection_error(error: ManagerError, selection: &ManagerRecoverySelection) -> ManagerError {
    match &selection.handoff {
        Some(binding) => bind_operation_error(error, &binding.operation_id),
        None => error,
    }
}

fn app_source_owner_ok(uid: u32) -> bool {
    // A trusted App is normally owned by the installing user, but a root/admin
    // installed /Applications bundle is equally valid read-only provenance.
    // This policy applies only to the App source; private runtime copies remain
    // strictly current-UID owned by `validate_private_executable`.
    uid == 0 || uid == unsafe { libc::getuid() }
}

fn validate_executable(path: &Path) -> Result<(), Code> {
    let meta = fs::symlink_metadata(path).map_err(|_| Code::Unsupported)?;
    if !path.is_absolute()
        || meta.file_type().is_symlink()
        || !meta.is_file()
        || !app_source_owner_ok(meta.uid())
        || meta.mode() & 0o111 == 0
        || meta.mode() & 0o7000 != 0
        || meta.mode() & 0o022 != 0
    {
        return Err(Code::Unsupported);
    }
    Ok(())
}

fn verify_private_dir(path: &Path) -> Result<(), Code> {
    let meta = fs::symlink_metadata(path).map_err(|_| Code::Protocol)?;
    if meta.file_type().is_symlink()
        || !meta.is_dir()
        || meta.uid() != unsafe { libc::getuid() }
        || meta.mode() & 0o777 != 0o700
        || meta.mode() & 0o7000 != 0
    {
        return Err(Code::Protocol);
    }
    Ok(())
}

fn validate_private_executable(path: &Path) -> Result<(), Code> {
    let meta = fs::symlink_metadata(path).map_err(|_| Code::Protocol)?;
    if meta.file_type().is_symlink()
        || !meta.is_file()
        || meta.uid() != unsafe { libc::getuid() }
        || meta.mode() & 0o777 != 0o700
        || meta.mode() & 0o7000 != 0
    {
        return Err(Code::Protocol);
    }
    Ok(())
}

fn open_private_read(path: &Path) -> Result<File, Code> {
    OpenOptions::new()
        .read(true)
        .custom_flags(libc::O_NOFOLLOW | libc::O_NONBLOCK)
        .open(path)
        .map_err(|_| Code::Protocol)
}

fn read_app_bounded(path: &Path, limit: usize) -> Result<Vec<u8>, Code> {
    let meta = fs::symlink_metadata(path).map_err(|_| Code::Unsupported)?;
    if meta.file_type().is_symlink()
        || !meta.is_file()
        || !app_source_owner_ok(meta.uid())
        || meta.mode() & 0o022 != 0
    {
        return Err(Code::Unsupported);
    }
    let file = OpenOptions::new()
        .read(true)
        .custom_flags(libc::O_NOFOLLOW | libc::O_NONBLOCK)
        .open(path)
        .map_err(|_| Code::Unsupported)?;
    let mut raw = Vec::new();
    file.take(limit as u64 + 1)
        .read_to_end(&mut raw)
        .map_err(|_| Code::Io)?;
    if raw.is_empty() || raw.len() > limit {
        return Err(Code::TooLarge);
    }
    Ok(raw)
}

fn read_private_bounded(path: &Path, limit: usize) -> Result<Vec<u8>, Code> {
    let meta = fs::symlink_metadata(path).map_err(|_| Code::Protocol)?;
    if meta.file_type().is_symlink()
        || !meta.is_file()
        || meta.uid() != unsafe { libc::getuid() }
        || meta.mode() & 0o777 != 0o600
        || meta.mode() & 0o7000 != 0
    {
        return Err(Code::Protocol);
    }
    let file = open_private_read(path)?;
    let mut raw = Vec::new();
    file.take(limit as u64 + 1)
        .read_to_end(&mut raw)
        .map_err(|_| Code::Io)?;
    if raw.is_empty() || raw.len() > limit {
        return Err(Code::TooLarge);
    }
    Ok(raw)
}

#[cfg(test)]
pub(crate) fn fixture_app(root: &Path, label: &str) -> (PathBuf, super::Build) {
    use std::os::unix::fs::PermissionsExt;
    let app = root.join(format!("Fixture {label}.app"));
    let macos = app.join("Contents/MacOS");
    let resources = app.join("Contents/Resources");
    fs::create_dir_all(&macos).unwrap();
    fs::create_dir_all(&resources).unwrap();
    fs::create_dir_all(app.join("Contents")).unwrap();
    let router = macos.join(crate::paths::CORE_EXECUTABLE_NAME);
    fs::write(&router, format!("#!/bin/sh\n# fixture {label}\n")).unwrap();
    fs::set_permissions(&router, fs::Permissions::from_mode(0o755)).unwrap();
    let gui = macos.join("sluice-gui");
    fs::write(&gui, b"#!/bin/sh\nexit 0\n").unwrap();
    fs::set_permissions(&gui, fs::Permissions::from_mode(0o755)).unwrap();
    let commit = "a".repeat(40);
    let mut file = fs::File::open(&router).unwrap();
    let binary_sha256 = sha256_reader(&mut file).unwrap();
    let build = super::Build {
        version: "fixture".into(),
        commit: commit.clone(),
        code_sha256: "b".repeat(64),
        binary_sha256: binary_sha256.clone(),
        build_id: format!("{commit}-{binary_sha256}"),
    };
    let contract = serde_json::json!({
        "schema_version": 1,
        "version": build.version,
        "commit": build.commit,
        "code_sha256": build.code_sha256,
        "os": "darwin",
        "arch": "arm64",
        "min_system": "26.0",
        "manager_ipc": {"major": 1, "minor": 0},
        "capabilities": [
            super::CAPABILITY_ACTIVATE,
            super::CAPABILITY_MANAGER_OWNED_CUSTOM_V1,
            super::CAPABILITY_MANAGER_HANDOFF_CLAIM_V1,
            super::CAPABILITY_MANAGER_OPERATION_RESULT_V1
        ],
        "control_contract": {"snapshot": "snapshot-v3-configured-v1", "configuration": "configuration-v3-v1"},
        "formats": {
            "config_toml": "toml-v4",
            "router_json": "router-json-v1",
            "credentials": "accounts-v1+router-auth-v1",
            "session_binding": "configured-session-bindings-v1",
            "migration_ledger_sha256": "c".repeat(64)
        },
        "pairing": {"source_build_id": format!("source-{label}"), "verified": true, "evidence": format!("fixture-{label}")}
    });
    fs::write(
        resources.join("core-runtime-contract.json"),
        serde_json::to_vec(&contract).unwrap(),
    )
    .unwrap();
    fs::set_permissions(
        resources.join("core-runtime-contract.json"),
        fs::Permissions::from_mode(0o644),
    )
    .unwrap();
    (app, build)
}

#[cfg(test)]
pub(crate) fn candidate_formats() -> FormatSet {
    FormatSet {
        config_toml: "toml-v4".into(),
        router_json: "router-json-v1".into(),
        credentials: "accounts-v1+router-auth-v1".into(),
        session_binding: "configured-session-bindings-v1".into(),
        migration_ledger_sha256: "c".repeat(64),
    }
}

#[cfg(test)]
pub(crate) fn write_candidate_exact(
    paths: &ManagerPaths,
    build: &super::Build,
    bytes: &[u8],
    auto_eligible: bool,
) -> Candidate {
    use std::os::unix::fs::PermissionsExt;
    fs::create_dir_all(&paths.root).unwrap();
    fs::set_permissions(&paths.root, fs::Permissions::from_mode(0o700)).unwrap();
    fs::create_dir_all(&paths.versions).unwrap();
    fs::set_permissions(&paths.versions, fs::Permissions::from_mode(0o700)).unwrap();
    let dir = paths.versions.join(&build.build_id);
    fs::create_dir_all(&dir).unwrap();
    fs::set_permissions(&dir, fs::Permissions::from_mode(0o700)).unwrap();
    let router = dir.join(crate::paths::CORE_EXECUTABLE_NAME);
    fs::write(&router, bytes).unwrap();
    fs::set_permissions(&router, fs::Permissions::from_mode(0o700)).unwrap();
    let manifest = serde_json::json!({
        "schema_version": 1,
        "build": build,
        "os": "darwin",
        "arch": "arm64",
        "min_system": "26.0",
        "manager_ipc": {"major": 1, "minor": 0},
        "capabilities": [
            super::CAPABILITY_ACTIVATE,
            super::CAPABILITY_FORCE_STOP,
            super::CAPABILITY_MANAGER_OWNED_CUSTOM_V1,
            super::CAPABILITY_MANAGER_HANDOFF_CLAIM_V1,
            super::CAPABILITY_MANAGER_OPERATION_RESULT_V1
        ],
        "control_contract": {"snapshot": "snapshot-v3-configured-v1", "configuration": "configuration-v3-v1"},
        "formats": {
            "config_toml": "toml-v4",
            "router_json": "router-json-v1",
            "credentials": "accounts-v1+router-auth-v1",
            "session_binding": "configured-session-bindings-v1",
            "migration_ledger_sha256": "c".repeat(64)
        },
        "auto_eligible": auto_eligible,
        "pairing": {"source_build_id": "fixture", "verified": true, "evidence": "fixture"}
    });
    let manifest_path = dir.join("runtime-manifest.json");
    fs::write(&manifest_path, serde_json::to_vec(&manifest).unwrap()).unwrap();
    fs::set_permissions(&manifest_path, fs::Permissions::from_mode(0o600)).unwrap();
    Candidate {
        candidate_id: build.build_id.clone(),
        path: router,
        manifest_path,
        build: build.clone(),
        formats: candidate_formats(),
        auto_eligible,
        settings_revision: None,
    }
}

#[cfg(test)]
pub(crate) fn write_candidate(
    paths: &ManagerPaths,
    build: &super::Build,
    auto_eligible: bool,
) -> Candidate {
    use std::os::unix::fs::PermissionsExt;
    fs::create_dir_all(&paths.root).unwrap();
    fs::set_permissions(&paths.root, fs::Permissions::from_mode(0o700)).unwrap();
    fs::create_dir_all(&paths.versions).unwrap();
    fs::set_permissions(&paths.versions, fs::Permissions::from_mode(0o700)).unwrap();
    let staging = paths
        .versions
        .join(format!(".staging-{}", build.binary_sha256));
    fs::create_dir_all(&staging).unwrap();
    fs::set_permissions(&staging, fs::Permissions::from_mode(0o700)).unwrap();
    let staged_router = staging.join(crate::paths::CORE_EXECUTABLE_NAME);
    fs::write(
        &staged_router,
        format!("#!/bin/sh\nexit 0\n# {}\n", build.build_id),
    )
    .unwrap();
    fs::set_permissions(&staged_router, fs::Permissions::from_mode(0o700)).unwrap();
    let mut file = fs::File::open(&staged_router).unwrap();
    let raw = sha256_reader(&mut file).unwrap();
    let mut build = build.clone();
    build.binary_sha256 = raw.clone();
    build.build_id = if build.official() {
        format!("{}-{raw}", build.commit)
    } else {
        format!("custom-{raw}")
    };
    let dir = paths.versions.join(&build.build_id);
    fs::rename(&staging, &dir).unwrap();
    let router = dir.join(crate::paths::CORE_EXECUTABLE_NAME);
    let manifest = serde_json::json!({
        "schema_version": 1,
        "build": build,
        "os": "darwin",
        "arch": "arm64",
        "min_system": "26.0",
        "manager_ipc": {"major": 1, "minor": 0},
        "capabilities": [
            super::CAPABILITY_ACTIVATE,
            super::CAPABILITY_FORCE_STOP,
            super::CAPABILITY_MANAGER_OWNED_CUSTOM_V1,
            super::CAPABILITY_MANAGER_HANDOFF_CLAIM_V1,
            super::CAPABILITY_MANAGER_OPERATION_RESULT_V1
        ],
        "control_contract": {"snapshot": "snapshot-v3-configured-v1", "configuration": "configuration-v3-v1"},
        "formats": {
            "config_toml": "toml-v4",
            "router_json": "router-json-v1",
            "credentials": "accounts-v1+router-auth-v1",
            "session_binding": "configured-session-bindings-v1",
            "migration_ledger_sha256": "c".repeat(64)
        },
        "auto_eligible": auto_eligible,
        "pairing": {"source_build_id": "fixture", "verified": true, "evidence": "fixture"}
    });
    let manifest_path = dir.join("runtime-manifest.json");
    fs::write(&manifest_path, serde_json::to_vec(&manifest).unwrap()).unwrap();
    fs::set_permissions(&manifest_path, fs::Permissions::from_mode(0o600)).unwrap();
    Candidate {
        candidate_id: build.build_id.clone(),
        path: router,
        manifest_path,
        build,
        formats: candidate_formats(),
        auto_eligible,
        settings_revision: None,
    }
}

fn app_bundle(executable: &Path) -> Option<PathBuf> {
    executable.ancestors().find_map(|ancestor| {
        if ancestor
            .extension()
            .is_some_and(|extension| extension == "app")
        {
            Some(ancestor.to_path_buf())
        } else {
            None
        }
    })
}

fn manager_lock_held(path: &Path) -> Result<bool, Code> {
    match open_manager_lock(path)? {
        Some(file) => lock_is_held(&file),
        None => Ok(false),
    }
}

fn open_manager_lock(path: &Path) -> Result<Option<File>, Code> {
    let uid = unsafe { libc::geteuid() };
    let mut parts = path.components().peekable();
    if parts.next() != Some(Component::RootDir) {
        return Err(Code::Io);
    }
    let dir_flags = libc::O_RDONLY | libc::O_DIRECTORY | libc::O_NOFOLLOW | libc::O_CLOEXEC;
    let mut dir = OpenOptions::new()
        .read(true)
        .custom_flags(dir_flags)
        .open("/")
        .map_err(|_| Code::Io)?;
    while let Some(Component::Normal(part)) = parts.next() {
        let name = CString::new(part.as_bytes()).map_err(|_| Code::Io)?;
        let last = parts.peek().is_none();
        let flags = if last {
            libc::O_RDWR | libc::O_NOFOLLOW | libc::O_CLOEXEC | libc::O_NONBLOCK
        } else {
            dir_flags
        };
        let fd = unsafe { libc::openat(dir.as_raw_fd(), name.as_ptr(), flags) };
        if fd < 0 {
            return match std::io::Error::last_os_error().raw_os_error() {
                Some(libc::ENOENT) => Ok(None),
                _ => Err(Code::Io),
            };
        }
        let child = unsafe { File::from_raw_fd(fd) };
        let meta = child.metadata().map_err(|_| Code::Io)?;
        if last {
            return if meta.is_file()
                && meta.uid() == uid
                && meta.mode() & 0o7777 == 0o600
                && meta.nlink() == 1
            {
                Ok(Some(child))
            } else {
                Err(Code::Io)
            };
        }
        // A root-owned sticky directory (e.g. /private/tmp) cannot let an
        // unrelated user replace the next component once its owner is checked.
        if !meta.is_dir()
            || (meta.uid() != uid && meta.uid() != 0)
            || (meta.mode() & 0o022 != 0 && !(meta.uid() == 0 && meta.mode() & 0o1000 != 0))
        {
            return Err(Code::Io);
        }
        dir = child;
    }
    Err(Code::Io)
}

fn lock_is_held(file: &File) -> Result<bool, Code> {
    if unsafe { libc::flock(file.as_raw_fd(), libc::LOCK_EX | libc::LOCK_NB) } == 0 {
        unsafe { libc::flock(file.as_raw_fd(), libc::LOCK_UN) };
        return Ok(false);
    }
    if std::io::Error::last_os_error().raw_os_error() == Some(libc::EWOULDBLOCK) {
        Ok(true)
    } else {
        Err(Code::Io)
    }
}

fn private_append(path: &Path) -> Result<File, Code> {
    let mut file = OpenOptions::new()
        .append(true)
        .create(true)
        .mode(0o600)
        .custom_flags(libc::O_NOFOLLOW | libc::O_NONBLOCK)
        .open(path)
        .map_err(|_| Code::Io)?;
    let meta = file.metadata().map_err(|_| Code::Io)?;
    if !meta.is_file() || meta.uid() != unsafe { libc::getuid() } {
        return Err(Code::Io);
    }
    file.set_permissions(fs::Permissions::from_mode(0o600))
        .map_err(|_| Code::Io)?;
    writeln!(file, "--- manager start ---").map_err(|_| Code::Io)?;
    Ok(file)
}

/// Classify one legacy/current name pair by metadata only. A symlink or a
/// non-directory is unsafe; both names present is a conflict for the user to
/// resolve by hand. This native guard runs before the shared Go preflight; the
/// Go owner repeats the full pinned classification itself.
fn migration_root_exists(path: &Path) -> Result<bool, Code> {
    match fs::symlink_metadata(path) {
        Ok(meta) if meta.file_type().is_symlink() || !meta.is_dir() => {
            Err(Code::PlatformMigrationFailed)
        }
        Ok(_) => Ok(true),
        Err(error) if error.kind() == std::io::ErrorKind::NotFound => Ok(false),
        Err(_) => Err(Code::PlatformMigrationFailed),
    }
}

const MIGRATION_PREFLIGHT_SCHEMA_VERSION: u64 = 1;
const MIGRATION_PREFLIGHT_KIND: &str = "migration_preflight";

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
enum PreflightAction {
    None,
    Migrate,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
enum PreflightLock {
    Absent,
    Held,
}

/// The exact positive result the trusted bundled Go preflight must print before
/// this native owner may ask a legacy manager to leave. It is a bounded,
/// path-free envelope: no directory, PID, build or credential may appear in it,
/// and any unknown key or value is a refusal.
#[derive(Clone, Debug, PartialEq, Eq)]
struct MigrationPreflightProof {
    action: PreflightAction,
    legacy_runtime: bool,
    legacy_manager_lock: PreflightLock,
    legacy_manager_socket: bool,
    legacy_core_running: bool,
}

/// Run the shared read-only Go preflight through the existing bounded
/// subprocess owner. Its exit-code and stderr mapping is unchanged, so a Go
/// refusal surfaces only as its stable code and is never treated as consent.
fn go_migration_preflight(
    executable: &Path,
    home: &Path,
) -> Result<MigrationPreflightProof, ManagerError> {
    let args = vec!["supervise".to_owned(), "migration-preflight".to_owned()];
    let raw = run_bounded(executable, &args, home).map_err(ManagerError::from)?;
    decode_migration_preflight(&raw)
}

/// Decode exactly the shared positive receipt. Anything else - a missing,
/// extra, reordered-type or duplicated field, an unknown action or lock value,
/// or a "none" receipt that still reports legacy state - is refused.
fn decode_migration_preflight(raw: &[u8]) -> Result<MigrationPreflightProof, ManagerError> {
    let value = decode_frame(raw).map_err(ManagerError::from)?;
    let object = exact_object(
        &value,
        &[
            "schema_version",
            "kind",
            "action",
            "legacy_runtime",
            "legacy_manager_lock",
            "legacy_manager_socket",
            "legacy_core_running",
        ],
        &[],
    )
    .map_err(ManagerError::from)?;
    let schema_version = required(object, "schema_version")
        .map_err(ManagerError::from)?
        .as_u64()
        .ok_or_else(|| ManagerError::new(Code::InvalidRequest))?;
    let kind = required(object, "kind")
        .map_err(ManagerError::from)?
        .as_str()
        .ok_or_else(|| ManagerError::new(Code::InvalidRequest))?;
    let action = match required(object, "action")
        .map_err(ManagerError::from)?
        .as_str()
        .ok_or_else(|| ManagerError::new(Code::InvalidRequest))?
    {
        "none" => PreflightAction::None,
        "migrate" => PreflightAction::Migrate,
        _ => return Err(Code::InvalidRequest.into()),
    };
    let lock = match required(object, "legacy_manager_lock")
        .map_err(ManagerError::from)?
        .as_str()
        .ok_or_else(|| ManagerError::new(Code::InvalidRequest))?
    {
        "absent" => PreflightLock::Absent,
        "held" => PreflightLock::Held,
        _ => return Err(Code::InvalidRequest.into()),
    };
    let boolean = |key: &str| {
        required(object, key)
            .map_err(ManagerError::from)?
            .as_bool()
            .ok_or_else(|| ManagerError::new(Code::InvalidRequest))
    };
    let proof = MigrationPreflightProof {
        action,
        legacy_runtime: boolean("legacy_runtime")?,
        legacy_manager_lock: lock,
        legacy_manager_socket: boolean("legacy_manager_socket")?,
        legacy_core_running: boolean("legacy_core_running")?,
    };
    if schema_version != MIGRATION_PREFLIGHT_SCHEMA_VERSION || kind != MIGRATION_PREFLIGHT_KIND {
        return Err(Code::InvalidRequest.into());
    }
    if proof.action == PreflightAction::None
        && (proof.legacy_runtime
            || proof.legacy_manager_lock != PreflightLock::Absent
            || proof.legacy_manager_socket
            || proof.legacy_core_running)
    {
        return Err(Code::InvalidRequest.into());
    }
    Ok(proof)
}

/// Ask a resident manager under the legacy runtime root to use its normal
/// ordered exit. The peer must be this user's process and its executable must
/// be exactly one private version copy. Anything else is never signalled: Go
/// then refuses the locked runtime instead of forcing it.
fn retire_legacy_manager(home: &Path) -> Result<(), ManagerError> {
    let root = crate::paths::legacy_data_root(home).join("runtime");
    if !migration_root_exists(&root)? {
        return Ok(());
    }
    retire_manager_at(ManagerPaths::for_root(root))
}

fn retire_manager_at(paths: ManagerPaths) -> Result<(), ManagerError> {
    paths.validate().map_err(ManagerError::from)?;
    let lock = open_manager_lock(&paths.lock)
        .map_err(|_| ManagerError::from(Code::PlatformMigrationFailed))?;
    let lock_held = lock
        .as_ref()
        .map(lock_is_held)
        .transpose()
        .map_err(|_| ManagerError::from(Code::PlatformMigrationFailed))?
        .unwrap_or(false);
    let socket = match fs::symlink_metadata(&paths.socket) {
        Ok(meta) => Some(meta),
        Err(error) if error.kind() == std::io::ErrorKind::NotFound => None,
        Err(_) => return Err(Code::PlatformMigrationFailed.into()),
    };
    let Some(socket) = socket else {
        if lock_held {
            return Err(Code::PlatformMigrationLocked.into());
        }
        return Ok(());
    };
    if socket.file_type().is_symlink()
        || !socket.file_type().is_socket()
        || socket.uid() != unsafe { libc::getuid() }
    {
        return Err(Code::PlatformMigrationIdentity.into());
    }
    let stream = match connect_until(&paths.socket, Instant::now() + RETIRE_IO_TIMEOUT) {
        Ok(stream) => stream,
        Err(Code::ConnectFailed) => {
            if lock_held {
                return Err(Code::PlatformMigrationLocked.into());
            }
            return Ok(());
        }
        Err(_) => return Err(Code::PlatformMigrationLocked.into()),
    };
    // A live listener is only this service when the released manager already
    // owns manager.lock before it listens; otherwise it is never signalled.
    if !lock_held {
        return Err(Code::PlatformMigrationIdentity.into());
    }
    let process =
        connected_peer(&stream).map_err(|_| ManagerError::from(Code::PlatformMigrationIdentity))?;
    let actual = process_executable(process.pid)
        .map_err(|_| ManagerError::from(Code::PlatformMigrationIdentity))?;
    drop(stream);
    // Digest verification can take longer than a manager's per-connection
    // deadline, so reconnect for the hello after the local proof completes.
    let (expected, build) = legacy_manager_copy(&paths, &actual)?;
    let mut stream = same_manager_peer(&paths.socket, process, &expected)
        .map_err(|_| ManagerError::from(Code::PlatformMigrationIdentity))?;
    verify_manager_hello(&mut stream, &build)
        .map_err(|_| ManagerError::from(Code::PlatformMigrationIdentity))?;
    drop(stream);
    let _held = same_manager_peer(&paths.socket, process, &expected)
        .map_err(|_| ManagerError::from(Code::PlatformMigrationIdentity))?;
    let lock = lock.ok_or(Code::PlatformMigrationIdentity)?;
    if !same_held_manager_lock(&paths.lock, &lock)
        .map_err(|_| ManagerError::from(Code::PlatformMigrationIdentity))?
    {
        return Err(Code::PlatformMigrationIdentity.into());
    }
    if unsafe { libc::kill(process.pid, libc::SIGTERM) } != 0 {
        return Err(Code::PlatformMigrationFailed.into());
    }
    // Wait only for the manager's own exit, never for Core; Go stops a running
    // Core through its authenticated control endpoint with the 40 s budget. The
    // advisory lock, not the socket file, is the ownership proof: an older
    // manager may leave a stale socket behind after releasing the lock, and Go
    // must still be able to rename the idle root.
    let deadline = Instant::now() + MANAGER_EXIT_TIMEOUT;
    loop {
        if !manager_lock_held(&paths.lock)
            .map_err(|_| ManagerError::from(Code::PlatformMigrationFailed))?
        {
            // Only a refused/absent endpoint proves the old manager stopped
            // serving; any successful connection means it still does.
            if let Err(Code::ConnectFailed) =
                connect_until(&paths.socket, Instant::now() + RETIRE_IO_TIMEOUT)
            {
                return Ok(());
            }
        }
        if Instant::now() >= deadline {
            return Err(Code::PlatformMigrationLocked.into());
        }
        std::thread::sleep(Duration::from_millis(50));
    }
}

fn same_held_manager_lock(path: &Path, lock: &File) -> Result<bool, Code> {
    let Some(current) = open_manager_lock(path)? else {
        return Ok(false);
    };
    let old = lock.metadata().map_err(|_| Code::Io)?;
    let new = current.metadata().map_err(|_| Code::Io)?;
    Ok(old.dev() == new.dev() && old.ino() == new.ino() && lock_is_held(lock)?)
}

fn legacy_manager_copy(
    paths: &ManagerPaths,
    actual: &Path,
) -> Result<(PathBuf, super::Build), ManagerError> {
    verify_private_dir(&paths.versions)
        .map_err(|_| ManagerError::from(Code::PlatformMigrationIdentity))?;
    let actual = fs::canonicalize(actual)
        .map_err(|_| ManagerError::from(Code::PlatformMigrationIdentity))?;
    let entries = fs::read_dir(&paths.versions)
        .map_err(|_| ManagerError::from(Code::PlatformMigrationIdentity))?;
    let mut matched = None;
    for entry in entries {
        let entry = entry.map_err(|_| ManagerError::from(Code::PlatformMigrationIdentity))?;
        let file_type = entry
            .file_type()
            .map_err(|_| ManagerError::from(Code::PlatformMigrationIdentity))?;
        if file_type.is_symlink() {
            return Err(Code::PlatformMigrationIdentity.into());
        }
        if !file_type.is_dir() {
            continue;
        }
        let candidate = crate::paths::core_executable_path(&entry.path())
            .map_err(|_| ManagerError::from(Code::PlatformMigrationIdentity))?;
        let meta = match fs::symlink_metadata(&candidate) {
            Ok(meta) => meta,
            Err(error) if error.kind() == std::io::ErrorKind::NotFound => continue,
            Err(_) => return Err(Code::PlatformMigrationIdentity.into()),
        };
        if meta.file_type().is_symlink()
            || !meta.is_file()
            || meta.uid() != unsafe { libc::getuid() }
        {
            return Err(Code::PlatformMigrationIdentity.into());
        }
        let canonical = fs::canonicalize(&candidate)
            .map_err(|_| ManagerError::from(Code::PlatformMigrationIdentity))?;
        if canonical != actual {
            continue;
        }
        if matched.is_some() {
            return Err(Code::PlatformMigrationIdentity.into());
        }
        let build = verified_private_build(&entry.path(), &candidate)
            .map_err(|_| ManagerError::from(Code::PlatformMigrationIdentity))?;
        matched = Some((canonical, build));
    }
    matched.ok_or_else(|| Code::PlatformMigrationIdentity.into())
}

fn decode_ensure_guard(raw: &[u8]) -> Result<(), Code> {
    let value = decode_frame(raw).map_err(|_| Code::Protocol)?;
    let object =
        exact_object(&value, &["schema_version", "status"], &[]).map_err(|_| Code::Protocol)?;
    if required(object, "schema_version")?.as_u64() != Some(1) {
        return Err(Code::Protocol);
    }
    match required(object, "status")?.as_str() {
        Some("attached" | "absent") => Ok(()),
        _ => Err(Code::Protocol),
    }
}

fn run_bounded(executable: &Path, args: &[String], home: &Path) -> Result<Vec<u8>, Code> {
    let mut child = Command::new(executable)
        .args(args)
        .env("HOME", home)
        .process_group(0)
        .stdin(Stdio::null())
        .stdout(Stdio::piped())
        .stderr(Stdio::piped())
        .spawn()
        .map_err(|_| Code::Io)?;
    let stdout = child.stdout.take().ok_or(Code::Io)?;
    let stderr = child.stderr.take().ok_or(Code::Io)?;
    let out_reader = std::thread::spawn(move || read_bounded(stdout, CLI_LIMIT));
    let err_reader = std::thread::spawn(move || read_bounded(stderr, MIGRATION_STDERR_LIMIT));
    let deadline = Instant::now() + CLI_TIMEOUT;
    let status = loop {
        if let Some(status) = child.try_wait().map_err(|_| Code::Io)? {
            break status;
        }
        if Instant::now() >= deadline {
            unsafe {
                libc::kill(-(child.id() as i32), libc::SIGKILL);
            }
            let _ = child.wait();
            let _ = out_reader.join();
            let _ = err_reader.join();
            return Err(Code::Timeout);
        }
        std::thread::sleep(Duration::from_millis(5));
    };
    let raw = out_reader.join().map_err(|_| Code::Io)?;
    let errors = err_reader.join().map_err(|_| Code::Io)?;
    if !status.success() {
        return Err(migration_code(&errors, status.code()).unwrap_or(Code::Io));
    }
    if raw.is_empty() || raw.len() > CLI_LIMIT {
        return Err(Code::TooLarge);
    }
    Ok(raw)
}

fn read_bounded(reader: impl Read, limit: usize) -> Vec<u8> {
    let mut raw = Vec::new();
    let _ = reader.take(limit as u64 + 1).read_to_end(&mut raw);
    raw
}

/// Map only the exact Go migration refusal line. The bounded detail after the
/// code is deliberately not parsed or surfaced, so arbitrary stderr can never
/// become user-visible text.
fn migration_code(stderr: &[u8], exit: Option<i32>) -> Option<Code> {
    if exit != Some(MIGRATION_EXIT) {
        return None;
    }
    let line_end = stderr
        .iter()
        .position(|byte| *byte == b'\n')
        .unwrap_or(stderr.len());
    let line = &stderr[..line_end];
    let rest = line
        .strip_prefix(b"model-router: ")
        .or_else(|| line.strip_prefix(b"router: "))?;
    let code_end = rest
        .iter()
        .position(|byte| *byte == b':')
        .unwrap_or(rest.len());
    Some(match &rest[..code_end] {
        b"platform_migration_conflict" => Code::PlatformMigrationConflict,
        b"platform_migration_locked" => Code::PlatformMigrationLocked,
        b"platform_migration_inflight" => Code::PlatformMigrationInflight,
        b"platform_migration_identity" => Code::PlatformMigrationIdentity,
        b"platform_migration_stop_timeout" => Code::PlatformMigrationStopTimeout,
        b"platform_migration_failed" => Code::PlatformMigrationFailed,
        _ => return None,
    })
}

/// The one fixed manager argv. It carries the verified private copy plus, for a
/// handoff selection, exactly the three frozen durable fields. No caller
/// executable, argv tail, PID, FD or environment token is ever accepted.
#[cfg(test)]
fn manager_run_argv(selection: &ManagerRecoverySelection) -> Vec<String> {
    manager_run_argv_with_isolation(selection, None)
}

/// The single argv construction owner shared by the production spawn and the
/// `cfg(test)` process-matrix delegate. `test_root` is always `None` in
/// production, so the production argv is unchanged. A test root appends only
/// the pre-existing `supervise run` isolation flag in the parser-required
/// position; the three frozen binding fields are never rewritten.
fn manager_run_argv_with_isolation(
    selection: &ManagerRecoverySelection,
    test_root: Option<&Path>,
) -> Vec<String> {
    let mut argv = vec![
        selection.candidate.path.to_string_lossy().into_owned(),
        "supervise".to_owned(),
        "run".to_owned(),
    ];
    if let Some(binding) = &selection.handoff {
        argv.extend([
            "--handoff-operation-id".to_owned(),
            binding.operation_id.as_str().to_owned(),
            "--handoff-request-digest".to_owned(),
            binding.request_digest.clone(),
            "--handoff-accepted-revision".to_owned(),
            binding.accepted_revision.as_str().to_owned(),
        ]);
    }
    if let Some(root) = test_root {
        argv.push("--test-runtime-root".to_owned());
        argv.push(root.to_string_lossy().into_owned());
    }
    argv
}

#[cfg(test)]
pub(crate) fn manager_run_argv_for_test(selection: &ManagerRecoverySelection) -> Vec<String> {
    manager_run_argv(selection)
}

#[cfg(test)]
pub(crate) fn manager_selection_for_test(candidate: &Candidate) -> ManagerRecoverySelection {
    ManagerRecoverySelection {
        schema_version: 1,
        kind: "manager_recovery_selection".into(),
        candidate: candidate.clone(),
        handoff: None,
    }
}

#[cfg(test)]
pub(crate) fn manager_selection_for_test_with_handoff(
    candidate: &Candidate,
    binding: &HandoffBinding,
) -> ManagerRecoverySelection {
    ManagerRecoverySelection {
        schema_version: 1,
        kind: "manager_recovery_selection".into(),
        candidate: candidate.clone(),
        handoff: Some(binding.clone()),
    }
}

/// The shared command construction owner. Production passes `test_root: None`
/// and therefore keeps its exact existing argv, environment, stdio and process
/// group; the `cfg(test)` matrix delegate passes the validated private test
/// root. Directory creation, private log creation and permissions are the same
/// owner for both, so there is no second spawn algorithm.
fn manager_command(
    paths: &ManagerPaths,
    home: &Path,
    selection: &ManagerRecoverySelection,
    test_root: Option<&Path>,
) -> Result<Command, ManagerError> {
    manager_command_with_stdio(paths, home, selection, test_root, None)
}
type ConfigureStdio<'a> = dyn FnMut(File, &mut Command) -> Result<(), Code> + 'a;

fn manager_command_with_stdio(
    paths: &ManagerPaths,
    home: &Path,
    selection: &ManagerRecoverySelection,
    test_root: Option<&Path>,
    configure: Option<&mut ConfigureStdio<'_>>,
) -> Result<Command, ManagerError> {
    // The selected private copy was re-verified by `spawn_selection`; the argv
    // carries only the frozen durable fields, never a caller executable or tail.
    fs::create_dir_all(&paths.root).map_err(|_| ManagerError::from(Code::Io))?;
    fs::create_dir_all(&paths.logs).map_err(|_| ManagerError::from(Code::Io))?;
    fs::set_permissions(&paths.root, fs::Permissions::from_mode(0o700))
        .map_err(|_| ManagerError::from(Code::Io))?;
    fs::set_permissions(&paths.logs, fs::Permissions::from_mode(0o700))
        .map_err(|_| ManagerError::from(Code::Io))?;
    let log = private_append(&paths.manager_log).map_err(ManagerError::from)?;
    let argv = manager_run_argv_with_isolation(selection, test_root);
    let mut command = Command::new(&argv[0]);
    command.args(&argv[1..]);
    command.process_group(0);
    if let Some(configure) = configure {
        configure(log, &mut command).map_err(ManagerError::from)?;
    } else {
        let stderr = log.try_clone().map_err(|_| ManagerError::from(Code::Io))?;
        command
            .stdin(Stdio::null())
            .stdout(Stdio::from(log))
            .stderr(Stdio::from(stderr));
    }
    if test_root.is_some() {
        // Test-only isolation: the synthetic matrix child receives only the
        // explicit private HOME, the pre-existing test-instance marker and
        // allowlisted toolchain paths. Everything the test runner exports is
        // cleared first, so it can never reach the child or its `ps eww`
        // receipt. Production (`test_root: None`) keeps its exact existing
        // inherited environment with only HOME set.
        #[cfg(test)]
        {
            command.env_clear();
            command.env("HOME", home).env("ROUTER_TEST_INSTANCE", "1");
            for key in TEST_CHILD_ENV_ALLOWLIST {
                if let Some(value) = std::env::var_os(key) {
                    command.env(key, value);
                }
            }
        }
        #[cfg(not(test))]
        {
            // Unreachable in production: only the cfg(test) delegate supplies a
            // test root. One shared owner still has a single behavior shape.
            command.env("HOME", home);
        }
    } else {
        command.env("HOME", home);
    }
    Ok(command)
}

/// Path/toolchain variables the cfg(test) spawn regression may pass to its
/// real capture child. Nothing else from the test runner is allowed through.
#[cfg(test)]
const TEST_CHILD_ENV_ALLOWLIST: &[&str] = &["PATH", "TMPDIR"];

fn start_manager_command(mut command: Command) -> Result<(), ManagerError> {
    command
        .spawn()
        .map(|_child| ())
        .map_err(|_| ManagerError::from(Code::Io))
}

fn spawn_manager_process(
    paths: &ManagerPaths,
    home: &Path,
    selection: &ManagerRecoverySelection,
) -> Result<(), ManagerError> {
    start_manager_command(manager_command(paths, home, selection, None)?)
}

/// The test-only delegate for the process matrix. It uses the same command
/// construction and start owner as production and differs only by the existing
/// `--test-runtime-root` flag plus the explicit marker. The root must be the
/// case's private, absolute runtime root under its own HOME and outside the
/// official Application Support tree; nothing about the production root guard
/// or environment trust is loosened.
#[cfg(test)]
pub(crate) fn spawn_manager_process_for_test(
    paths: &ManagerPaths,
    home: &Path,
    selection: &ManagerRecoverySelection,
) -> Result<(), ManagerError> {
    validate_spawn_test_root(home, &paths.root)?;
    start_manager_command(manager_command(paths, home, selection, Some(&paths.root))?)
}

#[cfg(test)]
fn validate_spawn_test_root(home: &Path, root: &Path) -> Result<(), ManagerError> {
    let official = crate::paths::data_root(home).join("runtime");
    if !root.is_absolute()
        || root == home
        || !root.starts_with(home)
        || root == official
        || root.starts_with(&official)
        || official.starts_with(root)
    {
        return Err(Code::Unsupported.into());
    }
    Ok(())
}

#[cfg(test)]
mod spawn_command_tests {
    use super::*;

    struct Harness {
        _root: tempfile::TempDir,
        paths: ManagerPaths,
        home: PathBuf,
        candidate: Candidate,
        selection: ManagerRecoverySelection,
        capture: PathBuf,
    }

    /// One private HOME with an explicit test runtime root (outside the official
    /// Application Support tree) and a candidate script that records the exact
    /// argv and environment it actually received.
    fn harness() -> Harness {
        let root = tempfile::tempdir().unwrap();
        let home = root.path().join("home");
        fs::create_dir_all(&home).unwrap();
        let paths = ManagerPaths::for_root(home.join("test-runtime"));
        let build = crate::manager::Build {
            version: "2.0.0".into(),
            commit: "a".repeat(40),
            code_sha256: "b".repeat(64),
            binary_sha256: "c".repeat(64),
            build_id: format!("{}-{}", "a".repeat(40), "c".repeat(64)),
        };
        let candidate = Candidate {
            candidate_id: build.build_id.clone(),
            path: home.join("router"),
            manifest_path: home.join("runtime-manifest.json"),
            build,
            formats: candidate_formats(),
            auto_eligible: true,
            settings_revision: None,
        };
        let capture = home.join("capture");
        // The reader polls for existence; publish only the complete argv/env.
        fs::write(
            &candidate.path,
            format!(
                "#!/bin/sh\n{{ printf 'PROGRAM %s\\n' \"$0\"; printf 'ARGV %s\\n' \"$@\"; env; }} > '{}.pending' && mv '{}.pending' '{}'\n",
                capture.display(),
                capture.display(),
                capture.display()
            ),
        )
        .unwrap();
        fs::set_permissions(&candidate.path, fs::Permissions::from_mode(0o700)).unwrap();
        let binding = HandoffBinding {
            operation_id: OperationId::parse("30000000000000000000000000000001").unwrap(),
            request_digest: "ab".repeat(32),
            accepted_revision: Revision::from_u64(7),
            successor_build: candidate.build.clone(),
            manifest_sha256: "cd".repeat(32),
        };
        let selection = manager_selection_for_test_with_handoff(&candidate, &binding);
        Harness {
            _root: root,
            paths,
            home,
            candidate,
            selection,
            capture,
        }
    }

    fn wait_capture(path: &Path) -> String {
        let deadline = Instant::now() + Duration::from_secs(5);
        loop {
            if let Ok(raw) = fs::read_to_string(path) {
                return raw;
            }
            assert!(
                Instant::now() < deadline,
                "the spawned script captured nothing"
            );
            std::thread::sleep(Duration::from_millis(20));
        }
    }

    fn captured_argv(raw: &str) -> (Option<String>, Vec<String>) {
        (
            raw.lines()
                .find_map(|line| line.strip_prefix("PROGRAM "))
                .map(str::to_owned),
            raw.lines()
                .filter_map(|line| line.strip_prefix("ARGV "))
                .map(str::to_owned)
                .collect(),
        )
    }

    /// The cfg(test) delegate must pass exactly the existing Go isolation flag
    /// (validated private root, parser position) and the explicit test-instance
    /// marker to the real child, not merely rely on the parent environment. The
    /// captured child environment must additionally be the explicit allowlist:
    /// a synthetic parent-only sentinel proves nothing else is inherited.
    #[test]
    fn manager_spawn_test_delegate_adds_only_explicit_isolation() {
        const SENTINEL: &str = "MR_COORD_PARENT_SENTINEL";
        let sentinel = format!("synthetic-{}", std::process::id());
        std::env::set_var(SENTINEL, &sentinel);
        let harness = harness();
        spawn_manager_process_for_test(&harness.paths, &harness.home, &harness.selection).unwrap();
        let raw = wait_capture(&harness.capture);
        std::env::remove_var(SENTINEL);
        let (program, argv) = captured_argv(&raw);
        assert_eq!(
            program.as_deref(),
            Some(harness.candidate.path.to_string_lossy().as_ref()),
            "the real child executable is the verified private copy"
        );
        let mut expected = manager_run_argv(&harness.selection)[1..].to_vec();
        expected.push("--test-runtime-root".into());
        expected.push(harness.paths.root.to_string_lossy().into_owned());
        assert_eq!(
            argv, expected,
            "the test child argv is not the frozen shape"
        );
        assert!(
            raw.lines().any(|line| line == "ROUTER_TEST_INSTANCE=1"),
            "the actual child must receive the explicit test marker"
        );
        assert!(
            raw.lines()
                .any(|line| line == format!("HOME={}", harness.home.to_string_lossy())),
            "the actual child must receive the private HOME"
        );
        assert!(
            !raw.contains(SENTINEL) && !raw.contains(&sentinel),
            "a parent-only sentinel reached the real capture child"
        );
        for line in raw.lines() {
            let Some((key, _)) = line.split_once('=') else {
                continue;
            };
            // `/bin/sh` itself adds PWD/SHLVL/_; they are shell-generated, not
            // inherited from the test runner.
            assert!(
                key == "HOME"
                    || key == "ROUTER_TEST_INSTANCE"
                    || TEST_CHILD_ENV_ALLOWLIST.contains(&key)
                    || matches!(key, "PWD" | "SHLVL" | "_"),
                "the real capture child inherited a non-allowlisted variable {key:?}"
            );
        }
    }

    #[test]
    fn manager_command_production_setup_is_unchanged() {
        let harness = harness();
        let production = manager_command(&harness.paths, &harness.home, &harness.selection, None)
            .expect("production command");
        let args = production
            .get_args()
            .map(|value| value.to_string_lossy().into_owned())
            .collect::<Vec<_>>();
        assert_eq!(args, manager_run_argv(&harness.selection)[1..]);
        assert_eq!(
            production.get_program(),
            harness.candidate.path.as_os_str(),
            "the production program is the verified private copy"
        );
        assert!(production.get_current_dir().is_none());
        let envs = production
            .get_envs()
            .map(|(key, value)| {
                (
                    key.to_string_lossy().into_owned(),
                    value.map(|value| value.to_string_lossy().into_owned()),
                )
            })
            .collect::<Vec<_>>();
        assert_eq!(
            envs,
            vec![(
                "HOME".to_owned(),
                Some(harness.home.to_string_lossy().into_owned())
            )],
            "production sets only HOME"
        );

        let test = manager_command(
            &harness.paths,
            &harness.home,
            &harness.selection,
            Some(&harness.paths.root),
        )
        .expect("test command");
        let test_args = test
            .get_args()
            .map(|value| value.to_string_lossy().into_owned())
            .collect::<Vec<_>>();
        assert_eq!(test_args.len(), args.len() + 2);
        assert_eq!(&test_args[..args.len()], &args[..]);
        assert_eq!(
            &test_args[args.len()..],
            &[
                "--test-runtime-root".to_owned(),
                harness.paths.root.to_string_lossy().into_owned()
            ],
            "the test argv differs only by the fixed isolation flag"
        );
        let mut test_envs = test
            .get_envs()
            .map(|(key, value)| {
                (
                    key.to_string_lossy().into_owned(),
                    value.map(|value| value.to_string_lossy().into_owned()),
                )
            })
            .collect::<Vec<_>>();
        test_envs.sort();
        assert!(
            test_envs.iter().all(|(key, _)| {
                key == "HOME"
                    || key == "ROUTER_TEST_INSTANCE"
                    || TEST_CHILD_ENV_ALLOWLIST.contains(&key.as_str())
            }),
            "the test command carries a non-allowlisted variable: {test_envs:?}"
        );
        assert_eq!(
            test_envs
                .iter()
                .filter(|(key, _)| key != "PATH" && key != "TMPDIR")
                .cloned()
                .collect::<Vec<_>>(),
            vec![
                (
                    "HOME".to_owned(),
                    Some(harness.home.to_string_lossy().into_owned())
                ),
                ("ROUTER_TEST_INSTANCE".to_owned(), Some("1".to_owned())),
            ]
        );
    }
}

#[cfg(test)]
mod ownership_tests {
    use super::*;

    #[test]
    fn app_source_accepts_root_or_current_owner_while_private_copies_stay_current_uid() {
        let current = unsafe { libc::getuid() };
        assert!(app_source_owner_ok(current));
        assert!(app_source_owner_ok(0));
        assert!(!app_source_owner_ok(current.wrapping_add(1)));
        let root = tempfile::tempdir().unwrap();
        let private = root.path().join("router");
        fs::write(&private, b"#!/bin/sh\n").unwrap();
        fs::set_permissions(&private, fs::Permissions::from_mode(0o700)).unwrap();
        assert!(validate_private_executable(&private).is_ok());
        let app = root.path().join("App.app/Contents/MacOS/model-router");
        fs::create_dir_all(app.parent().unwrap()).unwrap();
        fs::write(&app, b"#!/bin/sh\n").unwrap();
        fs::set_permissions(&app, fs::Permissions::from_mode(0o755)).unwrap();
        assert!(validate_executable(&app).is_ok());
        fs::set_permissions(&app, fs::Permissions::from_mode(0o775)).unwrap();
        assert_eq!(validate_executable(&app), Err(Code::Unsupported));
    }
}

#[cfg(test)]
mod retire_tests {
    use super::*;
    use std::{
        io::{Read, Write},
        os::unix::{ffi::OsStrExt, fs::PermissionsExt, net::UnixListener, net::UnixStream},
        process::{Child, Stdio},
        sync::atomic::{AtomicBool, Ordering},
    };

    const HELPER_ENV: &str = "MODEL_ROUTER_TEST_RETIRE_HELPER";
    const HELPER_ROOT_ENV: &str = "MODEL_ROUTER_TEST_RETIRE_ROOT";
    const HELPER_MODE_ENV: &str = "MODEL_ROUTER_TEST_RETIRE_MODE";
    const HELPER_EVIDENCE_ENV: &str = "MODEL_ROUTER_TEST_RETIRE_EVIDENCE";
    const HELPER_TEST: &str = "manager::bootstrap::retire_tests::retire_manager_helper";

    static HELPER_STOP: AtomicBool = AtomicBool::new(false);

    extern "C" fn helper_stop(_: libc::c_int) {
        HELPER_STOP.store(true, Ordering::SeqCst);
    }

    pub(super) fn private_paths(root: &Path) -> ManagerPaths {
        let paths = ManagerPaths::for_root(root.join("runtime"));
        fs::create_dir_all(&paths.versions).unwrap();
        fs::set_permissions(&paths.root, fs::Permissions::from_mode(0o700)).unwrap();
        fs::set_permissions(&paths.versions, fs::Permissions::from_mode(0o700)).unwrap();
        paths
    }

    /// `tempfile` honors TMPDIR, but macOS only accepts a `sun_path` up to 104
    /// bytes. A long review/CI TMPDIR would otherwise make the fixture fail to
    /// bind `manager.sock` before the helper can become ready. `/private/tmp`
    /// keeps the socket bounded; the directory is still unique, private and
    /// removed.
    pub(super) fn test_root() -> tempfile::TempDir {
        let root = tempfile::Builder::new()
            .prefix("mr-retire-")
            .tempdir_in("/private/tmp")
            .expect("short private test root");
        let socket = root.path().join("runtime").join("manager.sock");
        let length = socket.as_os_str().as_bytes().len();
        assert!(
            length < 104,
            "fixture socket path is {length} bytes: {}",
            socket.display()
        );
        root
    }

    fn build(tag: char) -> super::super::Build {
        let commit = tag.to_string().repeat(40);
        let binary = tag.to_string().repeat(64);
        super::super::Build {
            version: "0.1.18".into(),
            commit: commit.clone(),
            code_sha256: "d".repeat(64),
            binary_sha256: binary.clone(),
            build_id: format!("{commit}-{binary}"),
        }
    }

    fn install_copy(paths: &ManagerPaths, build: &super::super::Build, source: &Path) -> PathBuf {
        let dir = paths.versions.join(&build.build_id);
        fs::create_dir_all(&dir).unwrap();
        let router = dir.join(crate::paths::CORE_EXECUTABLE_NAME);
        fs::copy(source, &router).unwrap();
        fs::set_permissions(&router, fs::Permissions::from_mode(0o700)).unwrap();
        router
    }

    /// Install a byte-exact private copy with its runtime manifest. Unless a
    /// different digest is claimed, the manifest names the copy's true digest.
    pub(super) fn install_private_copy(
        paths: &ManagerPaths,
        source: &Path,
        name: &str,
        claimed_binary_sha256: Option<&str>,
    ) -> super::super::Build {
        let staging = paths.versions.join(".retire-staging");
        let _ = fs::remove_file(&staging);
        fs::copy(source, &staging).unwrap();
        fs::set_permissions(&staging, fs::Permissions::from_mode(0o700)).unwrap();
        let mut file = File::open(&staging).unwrap();
        let digest = sha256_reader(&mut file).unwrap();
        drop(file);
        let commit = "a".repeat(40);
        let binary_sha256 = claimed_binary_sha256.unwrap_or(&digest).to_owned();
        let build = super::super::Build {
            version: "0.1.19".into(),
            commit: commit.clone(),
            code_sha256: "b".repeat(64),
            binary_sha256: binary_sha256.clone(),
            build_id: format!("{commit}-{binary_sha256}"),
        };
        let dir = paths.versions.join(&build.build_id);
        fs::create_dir_all(&dir).unwrap();
        fs::set_permissions(&dir, fs::Permissions::from_mode(0o700)).unwrap();
        fs::rename(&staging, dir.join(name)).unwrap();
        write_private_manifest(&dir, &build);
        build
    }

    fn write_private_manifest(dir: &Path, build: &super::super::Build) {
        let manifest = serde_json::json!({
            "schema_version": 1,
            "build": build,
            "os": "darwin",
            "arch": "arm64",
            "min_system": "26.0",
            "manager_ipc": {"major": 1, "minor": 0},
            "capabilities": ["activate", "idle_stop"],
            "control_contract": {
                "snapshot": "snapshot-v3-configured-v1",
                "configuration": "configuration-v3-v1"
            },
            "formats": {
                "config_toml": "toml-v4",
                "router_json": "router-json-v1",
                "credentials": "accounts-v1+router-auth-v1",
                "session_binding": "configured-session-bindings-v1",
                "migration_ledger_sha256": "c".repeat(64)
            },
            "auto_eligible": true,
            "pairing": {
                "source_build_id": "retire-fixture",
                "verified": true,
                "evidence": "retire-fixture"
            }
        });
        let manifest_path = dir.join("runtime-manifest.json");
        fs::write(&manifest_path, serde_json::to_vec(&manifest).unwrap()).unwrap();
        fs::set_permissions(&manifest_path, fs::Permissions::from_mode(0o600)).unwrap();
    }

    pub(super) fn spawn_helper(
        paths: &ManagerPaths,
        build: &super::super::Build,
        name: &str,
        mode: &str,
        home: &Path,
    ) -> (Child, PathBuf) {
        let evidence = paths.root.join("retire-evidence.jsonl");
        let executable = paths.versions.join(&build.build_id).join(name);
        let child = Command::new(executable)
            .args(["--exact", HELPER_TEST, "--nocapture"])
            .env(HELPER_ENV, "1")
            .env(HELPER_ROOT_ENV, &paths.root)
            .env(HELPER_MODE_ENV, mode)
            .env(HELPER_EVIDENCE_ENV, &evidence)
            .env("HOME", home)
            .stdin(Stdio::null())
            .stdout(Stdio::null())
            .stderr(Stdio::null())
            .spawn()
            .unwrap();
        (child, evidence)
    }

    fn wait_socket(path: &Path) {
        let deadline = Instant::now() + Duration::from_secs(10);
        while !path.exists() {
            assert!(Instant::now() < deadline, "listener did not start");
            std::thread::sleep(Duration::from_millis(20));
        }
    }

    /// A verified helper takes its lock before it listens, exactly like the
    /// released manager. Waiting for both avoids racing the helper's start.
    pub(super) fn wait_ready(paths: &ManagerPaths, expects_lock: bool) {
        let deadline = Instant::now() + Duration::from_secs(10);
        loop {
            let listening = paths.socket.exists();
            let locked = manager_lock_held(&paths.lock).unwrap_or(false);
            if listening && (!expects_lock || locked) {
                return;
            }
            assert!(
                Instant::now() < deadline,
                "retirement helper did not become ready"
            );
            std::thread::sleep(Duration::from_millis(20));
        }
    }

    fn wait_exit(child: &mut Child) -> std::process::ExitStatus {
        let deadline = Instant::now() + Duration::from_secs(10);
        loop {
            if let Some(status) = child.try_wait().unwrap() {
                return status;
            }
            assert!(Instant::now() < deadline, "retirement helper did not exit");
            std::thread::sleep(Duration::from_millis(20));
        }
    }

    pub(super) fn stop(child: &mut Child) {
        unsafe {
            libc::kill(child.id() as libc::pid_t, libc::SIGKILL);
        }
        let _ = child.wait();
    }

    pub(super) fn evidence(path: &Path) -> Vec<serde_json::Value> {
        fs::read_to_string(path)
            .unwrap_or_default()
            .lines()
            .map(|line| serde_json::from_str(line).unwrap())
            .collect()
    }

    struct LockGuard(#[allow(dead_code)] File);

    impl LockGuard {
        fn take(path: &Path) -> Self {
            let file = OpenOptions::new()
                .read(true)
                .write(true)
                .create(true)
                .truncate(false)
                .mode(0o600)
                .open(path)
                .unwrap();
            file.set_permissions(fs::Permissions::from_mode(0o600))
                .unwrap();
            assert_eq!(
                unsafe { libc::flock(file.as_raw_fd(), libc::LOCK_EX | libc::LOCK_NB) },
                0
            );
            Self(file)
        }
    }

    #[test]
    fn retirement_rejects_unsafe_lock_proof() {
        use std::os::unix::fs::symlink;
        for kind in [
            "symlink",
            "public-file",
            "writable-parent",
            "symlink-parent",
        ] {
            let root = test_root();
            let paths = private_paths(root.path());
            let unrelated = root.path().join("other.lock");
            let _held = LockGuard::take(if kind == "symlink" {
                &unrelated
            } else {
                &paths.lock
            });
            let mut examined = paths.clone();
            match kind {
                "symlink" => symlink(&unrelated, &paths.lock).unwrap(),
                "public-file" => {
                    fs::set_permissions(&paths.lock, fs::Permissions::from_mode(0o644)).unwrap();
                }
                "writable-parent" => {
                    fs::set_permissions(&paths.root, fs::Permissions::from_mode(0o777)).unwrap();
                }
                "symlink-parent" => {
                    let alias = root.path().join("alias");
                    symlink(&paths.root, &alias).unwrap();
                    examined = ManagerPaths::for_root(alias);
                }
                _ => unreachable!(),
            }
            assert!(
                manager_lock_held(&examined.lock).is_err(),
                "accepted {kind}"
            );
        }
    }

    fn helper_reply(
        request: &super::super::Request,
        build: &super::super::Build,
        mode: &str,
    ) -> super::super::Reply {
        let mut hello = crate::manager::tests_support::hello();
        hello.manager_build = build.clone();
        let id = if mode == "wrong-id" {
            let mut value = request.id.as_str().to_owned();
            let last = value.pop().unwrap();
            value.push(if last == '0' { '1' } else { '0' });
            OperationId::parse(&value).unwrap()
        } else {
            request.id.clone()
        };
        if mode == "wrong-build" {
            hello.manager_build = super::super::Build {
                version: "0.1.20".into(),
                commit: "f".repeat(40),
                code_sha256: "d".repeat(64),
                binary_sha256: "e".repeat(64),
                build_id: format!("{}-{}", "f".repeat(40), "e".repeat(64)),
            };
        }
        super::super::Reply::success(id, super::super::ReplyResult::Hello(hello))
    }

    fn append_evidence(path: &Path, value: serde_json::Value) {
        let mut file = OpenOptions::new()
            .append(true)
            .create(true)
            .mode(0o600)
            .open(path)
            .unwrap();
        writeln!(file, "{}", serde_json::to_string(&value).unwrap()).unwrap();
    }

    /// The fake peer runs as a re-execution of this test binary copied to the
    /// private version path, so the kernel-reported executable and its bytes can
    /// satisfy the production check. It acquires manager.lock before listening,
    /// answers one hello per connection and exits through the SIGTERM handler.
    #[test]
    fn retire_manager_helper() {
        if std::env::var_os(HELPER_ENV).is_none() {
            return;
        }
        let root = PathBuf::from(std::env::var_os(HELPER_ROOT_ENV).expect("helper root"));
        let mode = std::env::var(HELPER_MODE_ENV).expect("helper mode");
        let evidence_path =
            PathBuf::from(std::env::var_os(HELPER_EVIDENCE_ENV).expect("helper evidence"));
        let paths = ManagerPaths::for_root(root);
        let version_dir = fs::read_dir(&paths.versions)
            .unwrap()
            .filter_map(Result::ok)
            .map(|entry| entry.path())
            .find(|path| path.is_dir())
            .expect("helper version directory");
        let manifest: serde_json::Value =
            serde_json::from_slice(&fs::read(version_dir.join("runtime-manifest.json")).unwrap())
                .unwrap();
        let build: super::super::Build = serde_json::from_value(manifest["build"].clone()).unwrap();
        let lock = {
            let file = OpenOptions::new()
                .read(true)
                .write(true)
                .create(true)
                .truncate(false)
                .mode(0o600)
                .open(&paths.lock)
                .unwrap();
            file.set_permissions(fs::Permissions::from_mode(0o600))
                .unwrap();
            if mode != "no-lock" {
                assert_eq!(
                    unsafe { libc::flock(file.as_raw_fd(), libc::LOCK_EX | libc::LOCK_NB) },
                    0
                );
            }
            Some(file)
        };
        HELPER_STOP.store(false, Ordering::SeqCst);
        unsafe {
            libc::signal(libc::SIGTERM, helper_stop as libc::sighandler_t);
        }
        let _ = fs::remove_file(&paths.socket);
        let listener = UnixListener::bind(&paths.socket).unwrap();
        fs::set_permissions(&paths.socket, fs::Permissions::from_mode(0o600)).unwrap();
        listener.set_nonblocking(true).unwrap();
        while !HELPER_STOP.load(Ordering::SeqCst) {
            match listener.accept() {
                Ok((mut stream, _)) => {
                    stream.set_nonblocking(false).unwrap();
                    let _ = stream.set_read_timeout(Some(Duration::from_secs(3)));
                    let mut header = [0u8; 4];
                    if stream.read_exact(&mut header).is_err() {
                        continue;
                    }
                    let length = u32::from_be_bytes(header) as usize;
                    if length == 0 || length > super::super::MAX_FRAME_BYTES {
                        continue;
                    }
                    let mut raw = vec![0u8; length];
                    if stream.read_exact(&mut raw).is_err() {
                        continue;
                    }
                    let request = match super::super::decode_request(&raw) {
                        Ok(value) => value,
                        Err(_) => continue,
                    };
                    let reply = helper_reply(&request, &build, &mode);
                    let encoded = reply.to_bytes().unwrap();
                    append_evidence(
                        &evidence_path,
                        serde_json::json!({
                            "event": "hello",
                            "request_id": request.id.as_str(),
                            "reply_id": reply.id.as_str(),
                            "v": reply.v,
                        }),
                    );
                    let mut frame = (encoded.len() as u32).to_be_bytes().to_vec();
                    frame.extend_from_slice(&encoded);
                    let _ = stream.write_all(&frame);
                }
                Err(error) if error.kind() == std::io::ErrorKind::WouldBlock => {
                    std::thread::sleep(Duration::from_millis(5));
                }
                Err(_) => break,
            }
        }
        let signalled = HELPER_STOP.load(Ordering::SeqCst);
        if signalled {
            append_evidence(&evidence_path, serde_json::json!({"event": "signalled"}));
        }
        drop(listener);
        if let Some(lock) = &lock {
            unsafe {
                libc::flock(lock.as_raw_fd(), libc::LOCK_UN);
            }
        }
        drop(lock);
        std::process::exit(if signalled { 0 } else { 1 });
    }

    #[test]
    fn retire_never_signals_this_process() {
        let root = test_root();
        let paths = private_paths(root.path());
        let build = build('4');
        install_copy(&paths, &build, Path::new("/bin/sh"));
        let _listener = UnixListener::bind(&paths.socket).unwrap();
        let error = retire_manager_process(&paths, &build).unwrap_err();
        assert_eq!(error.code, Code::Unsupported);
    }

    /// A copied `nc` can satisfy the private path and even a matching manifest,
    /// but it never answers the IPC hello. It is not a manager and is rejected.
    #[test]
    fn retire_manager_process_rejects_a_fake_peer_at_the_private_copy() {
        let root = test_root();
        let paths = private_paths(root.path());
        let build = install_private_copy(
            &paths,
            Path::new("/usr/bin/nc"),
            crate::paths::CORE_EXECUTABLE_NAME,
            None,
        );
        let _lock = LockGuard::take(&paths.lock);
        let mut child = Command::new(
            paths
                .versions
                .join(&build.build_id)
                .join(crate::paths::CORE_EXECUTABLE_NAME),
        )
        .args(["-lkU"])
        .arg(&paths.socket)
        .stdin(Stdio::null())
        .stdout(Stdio::null())
        .stderr(Stdio::null())
        .spawn()
        .unwrap();
        wait_socket(&paths.socket);
        let error = retire_manager_process(&paths, &build).unwrap_err();
        assert_eq!(error.code, Code::Unsupported);
        assert!(
            child.try_wait().unwrap().is_none(),
            "a fake peer is never signalled"
        );
        stop(&mut child);
    }

    #[test]
    fn retire_manager_process_signals_only_a_hello_verified_private_manager() {
        let root = test_root();
        let home = root.path().join("home");
        fs::create_dir_all(&home).unwrap();
        let paths = private_paths(root.path());
        let build = install_private_copy(
            &paths,
            &std::env::current_exe().unwrap(),
            crate::paths::CORE_EXECUTABLE_NAME,
            None,
        );
        let (mut child, evidence_path) = spawn_helper(
            &paths,
            &build,
            crate::paths::CORE_EXECUTABLE_NAME,
            "ok",
            &home,
        );
        wait_ready(&paths, true);
        retire_manager_process(&paths, &build).unwrap();
        let status = wait_exit(&mut child);
        assert!(
            status.success(),
            "the verified manager exited through its own path: {status}"
        );
        let events = evidence(&evidence_path);
        let hello = events
            .iter()
            .find(|value| value["event"] == "hello")
            .expect("the hello exchange is protocol evidence");
        assert_eq!(hello["request_id"], hello["reply_id"]);
        assert_eq!(hello["request_id"].as_str().unwrap().len(), 32);
        assert!(events.iter().any(|value| value["event"] == "signalled"));
        assert_eq!(manager_lock_held(&paths.lock), Ok(false));
    }

    /// The released manager only listens after it owns manager.lock. A live
    /// listener without that lock is not its service and is never signalled.
    #[test]
    fn retirement_rejects_a_live_manager_without_the_legacy_lock() {
        let root = test_root();
        let home = root.path().join("home");
        fs::create_dir_all(&home).unwrap();
        let paths = private_paths(root.path());
        let build = install_private_copy(
            &paths,
            &std::env::current_exe().unwrap(),
            crate::paths::LEGACY_CORE_EXECUTABLE_NAME,
            None,
        );
        let (mut child, evidence_path) = spawn_helper(
            &paths,
            &build,
            crate::paths::LEGACY_CORE_EXECUTABLE_NAME,
            "no-lock",
            &home,
        );
        wait_ready(&paths, false);
        let error = retire_manager_at(paths.clone()).unwrap_err();
        assert_eq!(error.code, Code::PlatformMigrationIdentity);
        assert!(
            child.try_wait().unwrap().is_none(),
            "a peer without the manager lock is never signalled"
        );
        assert!(
            evidence(&evidence_path).is_empty(),
            "the lock is checked before any hello"
        );
        stop(&mut child);
    }

    /// The authenticated build must be the private copy's own manifest digest,
    /// not merely a valid-looking build the peer names.
    #[test]
    fn retirement_rejects_a_private_copy_whose_digest_does_not_match_its_manifest() {
        let root = test_root();
        let home = root.path().join("home");
        fs::create_dir_all(&home).unwrap();
        let paths = private_paths(root.path());
        let claimed = "c".repeat(64);
        let build = install_private_copy(
            &paths,
            &std::env::current_exe().unwrap(),
            crate::paths::LEGACY_CORE_EXECUTABLE_NAME,
            Some(&claimed),
        );
        let (mut child, evidence_path) = spawn_helper(
            &paths,
            &build,
            crate::paths::LEGACY_CORE_EXECUTABLE_NAME,
            "ok",
            &home,
        );
        wait_ready(&paths, true);
        let error = retire_manager_at(paths.clone()).unwrap_err();
        assert_eq!(error.code, Code::PlatformMigrationIdentity);
        assert!(
            child.try_wait().unwrap().is_none(),
            "a copy whose bytes disagree with its manifest is never signalled"
        );
        assert!(
            evidence(&evidence_path).is_empty(),
            "the digest is verified before any hello"
        );
        stop(&mut child);
    }

    #[test]
    fn retirement_rejects_a_hello_that_does_not_echo_the_random_request_id() {
        let root = test_root();
        let home = root.path().join("home");
        fs::create_dir_all(&home).unwrap();
        let paths = private_paths(root.path());
        let build = install_private_copy(
            &paths,
            &std::env::current_exe().unwrap(),
            crate::paths::LEGACY_CORE_EXECUTABLE_NAME,
            None,
        );
        let (mut child, evidence_path) = spawn_helper(
            &paths,
            &build,
            crate::paths::LEGACY_CORE_EXECUTABLE_NAME,
            "wrong-id",
            &home,
        );
        wait_ready(&paths, true);
        let error = retire_manager_at(paths.clone()).unwrap_err();
        assert_eq!(error.code, Code::PlatformMigrationIdentity);
        assert!(
            child.try_wait().unwrap().is_none(),
            "a reply for another request never authorises a signal"
        );
        let events = evidence(&evidence_path);
        let hello = events
            .iter()
            .find(|value| value["event"] == "hello")
            .expect("a hello was attempted");
        assert_ne!(hello["request_id"], hello["reply_id"]);
        stop(&mut child);
    }

    #[test]
    fn retirement_rejects_a_hello_for_a_build_that_is_not_the_private_manifest() {
        let root = test_root();
        let home = root.path().join("home");
        fs::create_dir_all(&home).unwrap();
        let paths = private_paths(root.path());
        let build = install_private_copy(
            &paths,
            &std::env::current_exe().unwrap(),
            crate::paths::LEGACY_CORE_EXECUTABLE_NAME,
            None,
        );
        let (mut child, evidence_path) = spawn_helper(
            &paths,
            &build,
            crate::paths::LEGACY_CORE_EXECUTABLE_NAME,
            "wrong-build",
            &home,
        );
        wait_ready(&paths, true);
        let error = retire_manager_at(paths.clone()).unwrap_err();
        assert_eq!(error.code, Code::PlatformMigrationIdentity);
        assert!(
            child.try_wait().unwrap().is_none(),
            "a hello for another build never authorises a signal"
        );
        let events = evidence(&evidence_path);
        let hello = events
            .iter()
            .find(|value| value["event"] == "hello")
            .expect("a hello was attempted");
        assert_eq!(hello["request_id"], hello["reply_id"]);
        stop(&mut child);
    }

    #[test]
    fn retirement_never_signals_an_unverified_process() {
        let home = test_root();
        let paths = ManagerPaths::for_root(home.path().join("r"));
        fs::create_dir_all(&paths.root).unwrap();
        let mut child = Command::new("/usr/bin/nc")
            .args(["-lkU"])
            .arg(&paths.socket)
            .stdin(Stdio::null())
            .stdout(Stdio::null())
            .stderr(Stdio::null())
            .spawn()
            .unwrap();
        wait_socket(&paths.socket);
        let error = retire_manager_at(paths.clone()).unwrap_err();
        assert_eq!(error.code, Code::PlatformMigrationIdentity);
        assert!(
            child.try_wait().unwrap().is_none(),
            "an unverified peer is never signalled"
        );
        stop(&mut child);
    }

    #[test]
    fn stale_legacy_socket_without_a_listener_does_not_block_migration() {
        let home = test_root();
        let paths = ManagerPaths::for_root(home.path().join("r"));
        fs::create_dir_all(&paths.root).unwrap();
        let listener = std::os::unix::net::UnixListener::bind(&paths.socket).unwrap();
        drop(listener);
        assert!(fs::symlink_metadata(&paths.socket)
            .unwrap()
            .file_type()
            .is_socket());
        assert_eq!(retire_manager_at(paths), Ok(()));
    }

    /// Protocol evidence: the helper records the random request ID and the reply
    /// ID it returned. The retirement succeeds only after the hello matches, and
    /// it waits for the lock release and a non-serving (now stale) socket.
    #[test]
    fn retirement_accepts_the_legacy_router_name_and_only_signals_that_copy() {
        let root = test_root();
        let home = root.path().join("home");
        fs::create_dir_all(&home).unwrap();
        let paths = private_paths(root.path());
        let build = install_private_copy(
            &paths,
            &std::env::current_exe().unwrap(),
            crate::paths::LEGACY_CORE_EXECUTABLE_NAME,
            None,
        );
        let (mut child, evidence_path) = spawn_helper(
            &paths,
            &build,
            crate::paths::LEGACY_CORE_EXECUTABLE_NAME,
            "ok",
            &home,
        );
        wait_ready(&paths, true);
        retire_manager_at(paths.clone()).unwrap();
        let status = wait_exit(&mut child);
        assert!(
            status.success(),
            "the verified legacy manager exited through its own path: {status}"
        );
        assert_eq!(manager_lock_held(&paths.lock), Ok(false));
        assert!(fs::symlink_metadata(&paths.socket)
            .unwrap()
            .file_type()
            .is_socket());
        assert!(matches!(
            UnixStream::connect(&paths.socket),
            Err(error) if error.kind() == std::io::ErrorKind::ConnectionRefused
        ));
        let events = evidence(&evidence_path);
        let hello = events
            .iter()
            .find(|value| value["event"] == "hello")
            .expect("the hello exchange is protocol evidence");
        assert_eq!(hello["request_id"], hello["reply_id"]);
        let id = hello["request_id"].as_str().unwrap();
        assert_eq!(id.len(), 32);
        assert!(id
            .bytes()
            .all(|byte| byte.is_ascii_digit() || (b'a'..=b'f').contains(&byte)));
        assert!(events.iter().any(|value| value["event"] == "signalled"));
    }
}

#[cfg(test)]
mod migration_tests {
    use super::*;
    use std::{
        os::unix::fs::{symlink, PermissionsExt},
        process::Child,
    };

    fn write_preflight_script(home: &Path, body: &str) -> PathBuf {
        let script = home.join("router");
        fs::write(&script, body).unwrap();
        fs::set_permissions(&script, fs::Permissions::from_mode(0o700)).unwrap();
        script
    }

    fn receipt_script(home: &Path, stdout: &str) -> PathBuf {
        let payload = home.join("receipt.json");
        fs::write(&payload, stdout).unwrap();
        write_preflight_script(
            home,
            &format!(
                "#!/bin/sh\nprintf '%s\\n' \"$@\" > '{}'\ncat '{}'\n",
                home.join("router-args.log").display(),
                payload.display()
            ),
        )
    }

    fn migrate_receipt() -> String {
        serde_json::json!({
            "schema_version": 1,
            "kind": "migration_preflight",
            "action": "migrate",
            "legacy_runtime": true,
            "legacy_manager_lock": "held",
            "legacy_manager_socket": true,
            "legacy_core_running": true,
        })
        .to_string()
    }

    #[test]
    fn go_preflight_accepts_only_the_exact_positive_receipt() {
        let proof = decode_migration_preflight(migrate_receipt().as_bytes()).unwrap();
        assert_eq!(proof.action, PreflightAction::Migrate);
        assert!(proof.legacy_runtime);
        assert_eq!(proof.legacy_manager_lock, PreflightLock::Held);
        assert!(proof.legacy_manager_socket);
        assert!(proof.legacy_core_running);

        let none = serde_json::json!({
            "schema_version": 1,
            "kind": "migration_preflight",
            "action": "none",
            "legacy_runtime": false,
            "legacy_manager_lock": "absent",
            "legacy_manager_socket": false,
            "legacy_core_running": false,
        })
        .to_string();
        assert_eq!(
            decode_migration_preflight(none.as_bytes()).unwrap().action,
            PreflightAction::None
        );
    }

    #[test]
    fn go_preflight_rejects_any_non_exact_or_self_contradicting_receipt() {
        let base: serde_json::Value = serde_json::from_str(&migrate_receipt()).unwrap();
        let mutate = |key: &str, value: serde_json::Value| {
            let mut changed = base.clone();
            changed[key] = value;
            serde_json::to_vec(&changed).unwrap()
        };
        let remove = |key: &str| {
            let mut changed = base.clone();
            changed.as_object_mut().unwrap().remove(key);
            serde_json::to_vec(&changed).unwrap()
        };
        let cases: Vec<(&str, Vec<u8>)> = vec![
            ("empty", Vec::new()),
            ("not json", b"not json".to_vec()),
            ("array", b"[]".to_vec()),
            ("schema", mutate("schema_version", serde_json::json!(2))),
            ("schema string", mutate("schema_version", serde_json::json!("1"))),
            ("kind", mutate("kind", serde_json::json!("manager_recovery_selection"))),
            ("action", mutate("action", serde_json::json!("rename"))),
            ("action null", mutate("action", serde_json::Value::Null)),
            ("lock", mutate("legacy_manager_lock", serde_json::json!("locked"))),
            ("runtime", mutate("legacy_runtime", serde_json::json!("false"))),
            ("socket", mutate("legacy_manager_socket", serde_json::json!(0))),
            ("core", mutate("legacy_core_running", serde_json::Value::Null)),
            ("missing kind", remove("kind")),
            ("missing action", remove("action")),
            ("missing lock", remove("legacy_manager_lock")),
            (
                "extra key",
                {
                    let mut changed = base.clone();
                    changed["path"] = serde_json::json!("/Users/someone");
                    serde_json::to_vec(&changed).unwrap()
                },
            ),
            (
                "none with legacy runtime",
                ({
                    let mut changed = base.clone();
                    changed["action"] = serde_json::json!("none");
                    serde_json::to_vec(&changed).unwrap()
                }),
            ),
            (
                "duplicate key",
                b"{\"schema_version\":1,\"schema_version\":1,\"kind\":\"migration_preflight\",\"action\":\"migrate\",\"legacy_runtime\":true,\"legacy_manager_lock\":\"held\",\"legacy_manager_socket\":true,\"legacy_core_running\":true}".to_vec(),
            ),
        ];
        for (name, raw) in cases {
            assert_eq!(
                decode_migration_preflight(&raw).unwrap_err().code,
                Code::InvalidRequest,
                "accepted {name}"
            );
        }
    }

    #[test]
    fn go_preflight_runs_the_frozen_read_only_argv_with_the_private_home() {
        let home = tempfile::tempdir().unwrap();
        let script = receipt_script(home.path(), &migrate_receipt());
        let proof = go_migration_preflight(&script, home.path()).unwrap();
        assert_eq!(proof.action, PreflightAction::Migrate);
        let args = fs::read_to_string(home.path().join("router-args.log")).unwrap();
        assert_eq!(
            args, "supervise\nmigration-preflight\n",
            "the preflight argv carries no caller path"
        );
    }

    #[test]
    fn go_preflight_maps_a_refusal_and_never_surfaces_stderr() {
        let home = tempfile::tempdir().unwrap();
        let script = write_preflight_script(
            home.path(),
            "#!/bin/sh\nprintf 'model-router: platform_migration_locked: PRIVATE\\n' >&2\nexit 3\n",
        );
        assert_eq!(
            go_migration_preflight(&script, home.path())
                .unwrap_err()
                .code,
            Code::PlatformMigrationLocked
        );
        let script = write_preflight_script(
            home.path(),
            "#!/bin/sh\nprintf 'PRIVATE FAILURE\\n' >&2\nexit 3\n",
        );
        assert_eq!(
            go_migration_preflight(&script, home.path())
                .unwrap_err()
                .code,
            Code::Io
        );
    }

    /// A legacy manager under the home-derived legacy runtime root. The path is
    /// short enough for manager.sock to stay inside the 104-byte sun_path limit.
    fn legacy_paths(home: &Path) -> ManagerPaths {
        let paths = ManagerPaths::for_root(crate::paths::legacy_data_root(home).join("runtime"));
        fs::create_dir_all(&paths.versions).unwrap();
        fs::set_permissions(&paths.root, fs::Permissions::from_mode(0o700)).unwrap();
        fs::set_permissions(&paths.versions, fs::Permissions::from_mode(0o700)).unwrap();
        let socket = paths.socket.as_os_str().as_bytes().len();
        assert!(socket < 104, "fixture legacy socket path is {socket} bytes");
        paths
    }

    fn legacy_manager(home: &Path) -> (Child, PathBuf, ManagerPaths) {
        let paths = legacy_paths(home);
        let build = super::retire_tests::install_private_copy(
            &paths,
            &std::env::current_exe().unwrap(),
            crate::paths::LEGACY_CORE_EXECUTABLE_NAME,
            None,
        );
        let (child, evidence) = super::retire_tests::spawn_helper(
            &paths,
            &build,
            crate::paths::LEGACY_CORE_EXECUTABLE_NAME,
            "ok",
            home,
        );
        super::retire_tests::wait_ready(&paths, true);
        (child, evidence, paths)
    }

    /// The native owner must never signal a verified manager unless the trusted
    /// Go preflight returned the exact positive receipt for a pending migration.
    /// A refusal, malformed output or any other non-positive proof leaves the
    /// verified manager running and its lock held.
    #[test]
    fn preparation_keeps_the_verified_manager_when_go_proof_is_not_positive() {
        for (label, script, expected) in [
            (
                "migration failure",
                "#!/bin/sh\nprintf 'model-router: platform_migration_failed: PRIVATE\\n' >&2\nexit 3\n",
                Code::PlatformMigrationFailed,
            ),
            (
                "identity refusal",
                "#!/bin/sh\nprintf 'model-router: platform_migration_identity: PRIVATE\\n' >&2\nexit 3\n",
                Code::PlatformMigrationIdentity,
            ),
            (
                "malformed proof",
                "#!/bin/sh\nprintf '{\"schema_version\":1}\\n'\n",
                Code::InvalidRequest,
            ),
            (
                "truncated proof",
                "#!/bin/sh\nprintf 'not json\\n'\n",
                Code::InvalidRequest,
            ),
        ] {
            let root = super::retire_tests::test_root();
            let home = root.path();
            let (mut child, evidence_path, paths) = legacy_manager(home);
            let router = write_preflight_script(home, script);
            let runtime = Runtime::with_client(
                ManagerPaths::for_home(home),
                home.to_path_buf(),
                ManagerClient::new(home.join("manager.sock")),
            )
            .with_tools(router, home.join("App.app"));
            let error = runtime.prepare_legacy_migration().unwrap_err();
            assert_eq!(error.code, expected, "{label}");
            assert!(
                child.try_wait().unwrap().is_none(),
                "{label}: the verified legacy manager must stay alive"
            );
            assert!(
                super::retire_tests::evidence(&evidence_path).is_empty(),
                "{label}: no hello may be attempted before a positive proof"
            );
            assert!(
                manager_lock_held(&paths.lock).unwrap_or(false),
                "{label}: the manager keeps its lock"
            );
            super::retire_tests::stop(&mut child);
        }
    }

    /// An unsafe private legacy runtime is refused by the trusted Go preflight
    /// before retirement. The stand-in preflight observes the same 0755 layout
    /// the Go owner rejects and returns its stable refusal line; the verified
    /// manager must stay alive and keep its lock.
    #[test]
    fn unsafe_legacy_runtime_refusal_keeps_the_verified_manager_alive() {
        let root = super::retire_tests::test_root();
        let home = root.path();
        let (mut child, evidence_path, paths) = legacy_manager(home);
        fs::set_permissions(&paths.root, fs::Permissions::from_mode(0o755)).unwrap();
        let router = write_preflight_script(
            home,
            "#!/bin/sh\nmode=$(stat -f '%Lp' \"$HOME/Library/Application Support/LocalLLMRouter/runtime\")\nif [ \"$mode\" != \"700\" ]; then printf 'model-router: platform_migration_failed: unsafe private runtime\\n' >&2; exit 3; fi\nprintf '%s\\n' '{\"schema_version\":1,\"kind\":\"migration_preflight\",\"action\":\"migrate\",\"legacy_runtime\":true,\"legacy_manager_lock\":\"held\",\"legacy_manager_socket\":true,\"legacy_core_running\":false}'\n",
        );
        let runtime = Runtime::with_client(
            ManagerPaths::for_home(home),
            home.to_path_buf(),
            ManagerClient::new(home.join("manager.sock")),
        )
        .with_tools(router, home.join("App.app"));
        let error = runtime.prepare_legacy_migration().unwrap_err();
        assert_eq!(error.code, Code::PlatformMigrationFailed);
        assert!(
            child.try_wait().unwrap().is_none(),
            "an unsafe runtime must never authorise a manager signal"
        );
        assert!(
            super::retire_tests::evidence(&evidence_path).is_empty(),
            "no hello may reach a manager under an unsafe runtime"
        );
        assert!(manager_lock_held(&paths.lock).unwrap_or(false));
        super::retire_tests::stop(&mut child);
    }

    /// A deep symlinked ancestor of the legacy root passes the shallow native
    /// check, is refused by the trusted Go preflight, and leaves the verified
    /// manager running with nothing written.
    #[test]
    fn preparation_refuses_a_deep_symlinked_legacy_root_without_writing() {
        let root = super::retire_tests::test_root();
        let home = root.path();
        let (mut child, evidence_path, _paths) = legacy_manager(home);
        let library = home.join("Library");
        let moved = home.join("Library-real");
        fs::rename(&library, &moved).unwrap();
        symlink(&moved, &library).unwrap();
        let router = write_preflight_script(
            home,
            "#!/bin/sh\nif [ -L \"$HOME/Library\" ]; then printf 'model-router: platform_migration_failed: deep symlink\\n' >&2; exit 3; fi\nprintf '{\"schema_version\":1}\\n'\n",
        );
        let before = tree_snapshot(home);
        let runtime = Runtime::with_client(
            ManagerPaths::for_home(home),
            home.to_path_buf(),
            ManagerClient::new(home.join("manager.sock")),
        )
        .with_tools(router, home.join("App.app"));
        assert_eq!(
            runtime.prepare_legacy_migration().unwrap_err().code,
            Code::PlatformMigrationFailed
        );
        assert!(
            super::retire_tests::evidence(&evidence_path).is_empty(),
            "no hello may reach a manager under an unsafe root"
        );
        assert!(child.try_wait().unwrap().is_none());
        assert_eq!(before, tree_snapshot(home), "preparation wrote state");
        assert!(moved
            .join("Application Support/LocalLLMRouter/runtime/versions")
            .exists());
        super::retire_tests::stop(&mut child);
    }

    /// Shallow metadata of one private tree, used to prove a preparation path
    /// created, removed or rewrote nothing.
    fn tree_snapshot(root: &Path) -> Vec<(PathBuf, u32, u64)> {
        let mut entries = Vec::new();
        let mut stack = vec![root.to_path_buf()];
        while let Some(dir) = stack.pop() {
            let read = match fs::read_dir(&dir) {
                Ok(read) => read,
                Err(_) => continue,
            };
            for entry in read.flatten() {
                let path = entry.path();
                let meta = match fs::symlink_metadata(&path) {
                    Ok(meta) => meta,
                    Err(_) => continue,
                };
                entries.push((path.clone(), meta.mode(), meta.len()));
                if meta.is_dir() && !meta.file_type().is_symlink() {
                    stack.push(path);
                }
            }
        }
        entries.sort();
        entries
    }

    /// A positive "nothing to migrate" proof is not authority to signal either:
    /// it only means a legacy log root is pending, which needs no retirement.
    #[test]
    fn preparation_leaves_the_manager_when_the_go_proof_is_none() {
        let root = super::retire_tests::test_root();
        let home = root.path();
        let (mut child, evidence_path, paths) = legacy_manager(home);
        let router = write_preflight_script(
            home,
            "#!/bin/sh\nprintf '%s\\n' '{\"schema_version\":1,\"kind\":\"migration_preflight\",\"action\":\"none\",\"legacy_runtime\":false,\"legacy_manager_lock\":\"absent\",\"legacy_manager_socket\":false,\"legacy_core_running\":false}'\n",
        );
        let runtime = Runtime::with_client(
            ManagerPaths::for_home(home),
            home.to_path_buf(),
            ManagerClient::new(home.join("manager.sock")),
        )
        .with_tools(router, home.join("App.app"));
        runtime.prepare_legacy_migration().unwrap();
        assert!(
            child.try_wait().unwrap().is_none(),
            "a none proof never retires the manager"
        );
        assert!(super::retire_tests::evidence(&evidence_path).is_empty());
        assert!(manager_lock_held(&paths.lock).unwrap_or(false));
        super::retire_tests::stop(&mut child);
    }

    /// Preparation may read the legacy tree and run the trusted preflight, but
    /// it never creates the current roots, a lock, a socket or other state.
    #[test]
    fn preparation_creates_no_legacy_or_current_metadata_of_its_own() {
        let home = tempfile::tempdir().unwrap();
        let legacy = crate::paths::legacy_data_root(home.path());
        fs::create_dir_all(&legacy).unwrap();
        let script = receipt_script(home.path(), &migrate_receipt());
        let runtime = Runtime::with_client(
            ManagerPaths::for_home(home.path()),
            home.path().to_path_buf(),
            ManagerClient::new(home.path().join("manager.sock")),
        )
        .with_tools(script, home.path().join("App.app"));
        runtime.prepare_legacy_migration().unwrap();
        assert!(
            home.path().join("router-args.log").exists(),
            "the trusted Go preflight must run before retirement"
        );
        assert!(!crate::paths::data_root(home.path()).exists());
        assert!(!crate::paths::logs_root(home.path()).exists());
        assert!(!legacy.join("runtime").exists());
        assert!(!crate::paths::legacy_logs_root(home.path()).exists());
    }

    #[test]
    fn missing_legacy_root_never_runs_the_go_preflight_or_signals() {
        let home = tempfile::tempdir().unwrap();
        let script = write_preflight_script(
            home.path(),
            "#!/bin/sh\ntouch \"$HOME/preflight-ran\"\nexit 0\n",
        );
        let runtime = Runtime::with_client(
            ManagerPaths::for_home(home.path()),
            home.path().to_path_buf(),
            ManagerClient::new(home.path().join("manager.sock")),
        )
        .with_tools(script, home.path().join("App.app"));
        runtime.prepare_legacy_migration().unwrap();
        assert!(!home.path().join("preflight-ran").exists());
    }

    /// The native guard still refuses an unsafe current root on a clean
    /// install, before any subprocess, retirement or write.
    #[test]
    fn an_unsafe_current_root_is_refused_without_a_legacy_root_or_preflight() {
        for path in [crate::paths::data_root, crate::paths::logs_root] {
            let home = tempfile::tempdir().unwrap();
            let target = path(home.path());
            fs::create_dir_all(target.parent().unwrap()).unwrap();
            let real = home.path().join("real");
            fs::create_dir(&real).unwrap();
            symlink(&real, &target).unwrap();
            let script = write_preflight_script(
                home.path(),
                "#!/bin/sh\ntouch \"$HOME/preflight-ran\"\nexit 0\n",
            );
            let runtime = Runtime::with_client(
                ManagerPaths::for_home(home.path()),
                home.path().to_path_buf(),
                ManagerClient::new(home.path().join("manager.sock")),
            )
            .with_tools(script, home.path().join("App.app"));
            assert_eq!(
                runtime.prepare_legacy_migration().unwrap_err().code,
                Code::PlatformMigrationFailed
            );
            assert!(!home.path().join("preflight-ran").exists());
            assert!(fs::symlink_metadata(&target).unwrap().is_symlink());
        }
    }

    #[test]
    fn missing_legacy_root_has_nothing_to_retire() {
        let home = tempfile::tempdir().unwrap();
        assert_eq!(retire_legacy_manager(home.path()), Ok(()));
    }

    #[test]
    fn manager_resolution_maps_a_go_conflict_and_never_runs_bootstrap() {
        let home = tempfile::tempdir().unwrap();
        let legacy = crate::paths::legacy_data_root(home.path());
        fs::create_dir_all(legacy.join("runtime")).unwrap();
        fs::create_dir_all(crate::paths::data_root(home.path())).unwrap();
        let app = home.path().join("Fixture.app");
        fs::create_dir_all(app.join("Contents/MacOS")).unwrap();
        let script = write_preflight_script(
            home.path(),
            "#!/bin/sh\ncase \"$*\" in *migration-preflight*) printf 'model-router: platform_migration_conflict: PRIVATE\\n' >&2; exit 3;; esac\ntouch \"$HOME/bootstrap-ran\"\nexit 3\n",
        );
        let runtime = Runtime::with_client(
            ManagerPaths::for_home(home.path()),
            home.path().to_path_buf(),
            ManagerClient::new(home.path().join("manager.sock")),
        )
        .with_tools(script, app);
        assert_eq!(
            runtime.resolve_manager().unwrap_err().code,
            Code::PlatformMigrationConflict
        );
        assert!(!home.path().join("bootstrap-ran").exists());
    }

    #[test]
    fn migration_code_accepts_only_the_exact_go_refusal_lines() {
        for prefix in ["router: ", "model-router: "] {
            for (code, expected) in [
                ("conflict", Code::PlatformMigrationConflict),
                ("locked", Code::PlatformMigrationLocked),
                ("inflight", Code::PlatformMigrationInflight),
                ("identity", Code::PlatformMigrationIdentity),
                ("stop_timeout", Code::PlatformMigrationStopTimeout),
                ("failed", Code::PlatformMigrationFailed),
            ] {
                let line = format!("{prefix}platform_migration_{code}: secret\n");
                assert_eq!(
                    migration_code(line.as_bytes(), Some(3)),
                    Some(expected),
                    "{line:?}"
                );
                let bare = format!("{prefix}platform_migration_{code}");
                assert_eq!(
                    migration_code(bare.as_bytes(), Some(3)),
                    Some(expected),
                    "{bare:?}"
                );
            }
        }
        for (line, exit) in [
            (
                b"router: platform_migration_conflict: secret\n".as_slice(),
                1,
            ),
            (b"router: io: secret\n".as_slice(), 3),
            (b"model-router: io: secret\n".as_slice(), 3),
            (b"router2: platform_migration_conflict\n".as_slice(), 3),
            (
                b" model-router: platform_migration_conflict\n".as_slice(),
                3,
            ),
            (b"model-router:platform_migration_conflict\n".as_slice(), 3),
            (b"SECRET\n".as_slice(), 3),
        ] {
            assert_eq!(migration_code(line, Some(exit)), None, "{line:?}");
        }
    }

    #[test]
    fn run_bounded_maps_migration_refusals_and_never_surfaces_stderr() {
        let home = tempfile::tempdir().unwrap();
        let script = home.path().join("bootstrap");
        fs::write(
            &script,
            "#!/bin/sh\nprintf 'model-router: platform_migration_locked: PRIVATE\\n' >&2\nexit 3\n",
        )
        .unwrap();
        fs::set_permissions(&script, fs::Permissions::from_mode(0o700)).unwrap();
        assert_eq!(
            run_bounded(&script, &[], home.path()),
            Err(Code::PlatformMigrationLocked)
        );
        fs::write(
            &script,
            "#!/bin/sh\nprintf 'PRIVATE FAILURE\\n' >&2\nexit 3\n",
        )
        .unwrap();
        assert_eq!(run_bounded(&script, &[], home.path()), Err(Code::Io));
    }
}
