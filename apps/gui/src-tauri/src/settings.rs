use crate::{error::Code, manager::ManagerError};
use serde::{Deserialize, Serialize};
use std::{
    fs,
    io::{Read, Write},
    os::unix::fs::PermissionsExt,
    path::{Path, PathBuf},
    sync::{
        atomic::{AtomicBool, AtomicU64, Ordering},
        Arc, Mutex,
    },
};

#[derive(Clone, Copy, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum RouterSource {
    Bundled,
    Custom,
}

#[derive(Clone, Debug, PartialEq, Eq, Serialize)]
pub struct Settings {
    pub router_source: RouterSource,
    pub router_path: String,
    pub config_path: Option<String>,
    pub state_dir: Option<String>,
    #[serde(default)]
    pub auto_start_core: bool,
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct StoredSettings {
    #[serde(default)]
    router_source: Option<RouterSource>,
    router_path: String,
    config_path: Option<String>,
    state_dir: Option<String>,
    #[serde(default)]
    auto_start_core: bool,
}
impl<'de> Deserialize<'de> for Settings {
    fn deserialize<D: serde::Deserializer<'de>>(deserializer: D) -> Result<Self, D::Error> {
        let stored = StoredSettings::deserialize(deserializer)?;
        let router_source = stored
            .router_source
            .unwrap_or(if stored.router_path.is_empty() {
                RouterSource::Bundled
            } else {
                RouterSource::Custom
            });
        Ok(Self {
            router_source,
            router_path: stored.router_path,
            config_path: stored.config_path,
            state_dir: stored.state_dir,
            auto_start_core: stored.auto_start_core,
        })
    }
}

impl Settings {
    pub fn defaults(_home: &Path) -> Self {
        Self {
            router_source: RouterSource::Bundled,
            router_path: String::new(),
            config_path: None,
            state_dir: None,
            auto_start_core: false,
        }
    }
    pub fn validate(&self) -> Result<(), Code> {
        if !self.router_path.is_empty() {
            validate_path(&self.router_path, false)?;
        }
        if let Some(path) = &self.config_path {
            validate_path(path, false)?;
        }
        if let Some(path) = &self.state_dir {
            validate_path(path, true)?;
        }
        Ok(())
    }
}

fn validate_path(value: &str, directory: bool) -> Result<(), Code> {
    let path = Path::new(value);
    if !path.is_absolute()
        || value.chars().any(char::is_control)
        || value.split('/').any(|p| p == "." || p == "..")
    {
        return Err(Code::SettingsInvalid);
    }
    match fs::metadata(path) {
        Ok(meta)
            if if directory {
                meta.is_dir()
            } else {
                meta.is_file()
            } =>
        {
            Ok(())
        }
        Err(e) if e.kind() == std::io::ErrorKind::NotFound => Ok(()),
        _ => Err(Code::SettingsInvalid),
    }
}

fn apply_launch_target(settings: &mut Settings, target: &crate::manager::LaunchTarget) {
    settings.config_path = Some(target.config_path.clone());
    settings.state_dir = Some(target.state_dir.clone());
    match target.source.as_str() {
        "bundled" => settings.router_source = RouterSource::Bundled,
        "custom" => settings.router_source = RouterSource::Custom,
        _ => {}
    }
}

const LIGHTWEIGHT_MODE_FILE: &str = "gui-lightweight-mode.json";
const LIGHTWEIGHT_MODE_LIMIT: usize = 64;
const OPENCODE_TARGET_FILE: &str = "gui-opencode-target.json";
const OPENCODE_TARGET_LIMIT: usize = 8192;

#[derive(Deserialize, Serialize)]
#[serde(deny_unknown_fields)]
struct StoredOpenCodeTarget {
    path: String,
}

fn valid_opencode_target(path: &Path) -> bool {
    let Some(raw) = path.to_str() else {
        return false;
    };
    path.is_absolute()
        && raw.len() <= 4096
        && !raw.contains('\0')
        && raw.split('/').all(|part| part != "." && part != "..")
        && path
            .extension()
            .and_then(|extension| extension.to_str())
            .is_some_and(|extension| {
                extension.eq_ignore_ascii_case("json") || extension.eq_ignore_ascii_case("jsonc")
            })
}

pub(crate) fn valid_opencode_target_text(raw: &str) -> bool {
    valid_opencode_target(Path::new(raw))
}

#[derive(Clone, Debug, PartialEq, Eq)]
pub struct AuthorityObservation {
    pub revision: crate::manager::Revision,
    pub target: Option<crate::manager::LaunchTarget>,
}

// Call update once, holding the child lock throughout; lock order is child -> settings.
pub trait CoreOwnership: Send + Sync {
    /// Immutable native App metadata; no manager observation or source validation.
    fn app_source(&self) -> Option<PathBuf> {
        None
    }

    fn with_running(
        &self,
        update: &mut dyn FnMut(bool) -> Result<(), ManagerError>,
    ) -> Result<(), ManagerError>;

    /// An explicit settings save may establish authority before its first
    /// observation. Plain reads never invoke this operation-owned preparation.
    fn prepare_mutation(&self) -> Result<(), ManagerError> {
        Ok(())
    }

    /// One cross-GUI authority observation. A transport failure is unknown and
    /// callers must not turn it into "not running".
    fn observe(&self) -> Result<Option<AuthorityObservation>, ManagerError> {
        Ok(None)
    }

    /// The quit-owned observation. Production overrides this with a read that
    /// never recovers authority or spawns a manager; exiting must not create
    /// an owner merely to read its own settings/paths.
    fn observe_quit(&self) -> Result<Option<AuthorityObservation>, ManagerError> {
        self.observe()
    }

    /// A revalidated private candidate copy for approved execution paths.
    fn candidate_path(&self, _candidate_id: &str) -> Option<PathBuf> {
        None
    }

    /// Manager transaction that must be durably accepted before the local
    /// compatibility cache is rewritten. `expected` is the revision observed by
    /// this GUI, never a fresh status rebase. Tests and legacy owners no-op.
    fn configure(
        &self,
        _expected: Option<&crate::manager::Revision>,
        _previous: &Settings,
        _next: &Settings,
    ) -> Result<(), ManagerError> {
        Ok(())
    }
}

pub(crate) struct TargetSnapshot {
    pub(crate) revision: u64,
    pub(crate) paths: crate::paths::CorePaths,
}

pub struct SettingsStore {
    home: PathBuf,
    app_config_dir: PathBuf,
    executable: Option<PathBuf>,
    path: PathBuf,
    ownership: Arc<dyn CoreOwnership>,
    lock: Mutex<()>,
    adopted: Mutex<Option<crate::paths::CorePaths>>,
    observed: Mutex<Option<AuthorityObservation>>,
    quit_observed: Mutex<Option<AuthorityObservation>>,
    // Monotonic across every native target change, including A -> B -> A, so
    // an observation can be conditionally committed against the revision it
    // actually verified.
    target_revision: AtomicU64,
    identity_transition: Mutex<Option<Arc<dyn Fn() + Send + Sync>>>,
    operation: AtomicBool,
    #[cfg(debug_assertions)]
    trial: Option<crate::c4_trial::Guard>,
    #[cfg(debug_assertions)]
    lifecycle: Option<crate::lifecycle_probe::Guard>,
    #[cfg(debug_assertions)]
    lifecycle_requested: bool,
    #[cfg(debug_assertions)]
    privacy: Option<crate::privacy_probe::Guard>,
}
pub(crate) struct Operation<'a>(&'a AtomicBool);
impl Drop for Operation<'_> {
    fn drop(&mut self) {
        self.0.store(false, Ordering::Release);
    }
}

#[derive(Debug, PartialEq, Eq, Serialize)]
#[serde(rename_all = "snake_case")]
pub enum TokenStatus {
    Ok,
    Missing,
    Invalid,
}

/// One immutable renderer edit basis: the effective settings and the manager
/// revision observed with them. The revision is carried explicitly by the
/// eventual save instead of being reread from shared mutable state.
#[derive(Debug, Serialize)]
pub struct SettingsView {
    pub settings: Settings,
    pub authority_revision: Option<String>,
}

#[derive(Debug, Serialize)]
pub struct SettingsStatus {
    pub app_source: Option<String>,
    pub router_source: RouterSource,
    pub effective_router_path: Option<String>,
    pub router_available: bool,
    pub config_path: String,
    pub state_dir: String,
    pub control_addr: Option<String>,
    pub config_error: Option<Code>,
    pub token: TokenStatus,
}

impl SettingsStore {
    pub(crate) fn home(&self) -> &Path {
        &self.home
    }
    pub(crate) fn app_config_dir(&self) -> &Path {
        &self.app_config_dir
    }
    pub(crate) fn reserve(&self) -> Result<Operation<'_>, Code> {
        self.operation
            .compare_exchange(false, true, Ordering::Acquire, Ordering::Relaxed)
            .map_err(|_| Code::CoreRunning)?;
        Ok(Operation(&self.operation))
    }
    #[cfg(test)]
    pub(crate) fn adopt(&self, config: PathBuf, state: PathBuf) -> Result<(), Code> {
        let _operation = self.reserve()?;
        let mut settings = self.get()?;
        settings.config_path = Some(config.to_string_lossy().into());
        settings.state_dir = Some(state.to_string_lossy().into());
        self.adopt_reserved(self.paths_for(&settings)?)
    }
    pub(crate) fn adopt_reserved(&self, paths: crate::paths::CorePaths) -> Result<(), Code> {
        let changed = {
            let mut adopted = self.adopted.lock().map_err(|_| Code::Io)?;
            let changed = adopted.as_ref() != Some(&paths);
            if changed {
                *adopted = Some(paths);
                self.target_revision.fetch_add(1, Ordering::SeqCst);
            }
            changed
        };
        if changed {
            self.notify_identity_transition();
        }
        Ok(())
    }
    /// Reads the target revision and paths under the same adopted lock, so an
    /// authority record cannot combine one target's revision with another's
    /// paths.
    pub(crate) fn target_snapshot(&self) -> Result<TargetSnapshot, Code> {
        loop {
            let adopted = self.adopted.lock().map_err(|_| Code::Io)?;
            let revision = self.target_revision.load(Ordering::SeqCst);
            if let Some(paths) = adopted.as_ref() {
                return Ok(TargetSnapshot {
                    revision,
                    paths: paths.clone(),
                });
            }
            drop(adopted);
            let paths = self.paths_for(&self.get()?)?;
            let adopted = self.adopted.lock().map_err(|_| Code::Io)?;
            if self.target_revision.load(Ordering::SeqCst) == revision && adopted.is_none() {
                return Ok(TargetSnapshot { revision, paths });
            }
        }
    }
    pub(crate) fn set_identity_transition_observer(&self, observer: Arc<dyn Fn() + Send + Sync>) {
        if let Ok(mut slot) = self.identity_transition.lock() {
            *slot = Some(observer);
        }
    }
    fn notify_identity_transition(&self) {
        let observer = self
            .identity_transition
            .lock()
            .ok()
            .and_then(|slot| slot.clone());
        if let Some(observer) = observer {
            observer();
        }
    }
    pub(crate) fn observe_snapshot(
        &self,
        paths: &crate::paths::CorePaths,
        snapshot: &serde_json::Value,
    ) -> Result<TargetSnapshot, Code> {
        let _operation = self.reserve()?;
        if self.core_paths()? != *paths {
            return Err(Code::CoreRunning);
        }
        if snapshot["settings"]["config_path"].as_str() != paths.config.to_str()
            || snapshot["settings"]["control_addr"].as_str() != Some(&paths.control_addr()?)
        {
            return Err(Code::ConfigInvalid);
        }
        let pid = snapshot["core"]["pid"]
            .as_u64()
            .and_then(|v| u32::try_from(v).ok())
            .filter(|v| *v > 0)
            .ok_or(Code::ConfigInvalid)?;
        let started_at = snapshot["core"]["started_at"]
            .as_u64()
            .ok_or(Code::ConfigInvalid)?;
        let mut next = paths.clone();
        next.verified = Some(crate::paths::VerifiedTarget {
            identity: crate::services::Identity { pid, started_at },
            control_addr: paths.control_addr()?,
            data_addr: crate::paths::loopback_addr(
                snapshot["settings"]["data_addr"]
                    .as_str()
                    .ok_or(Code::ConfigInvalid)?,
            )?,
        });
        self.adopt_reserved(next)?;
        self.target_snapshot()
    }
    fn clear_adopted_if_any(&self) -> Result<bool, Code> {
        let mut adopted = self.adopted.lock().map_err(|_| Code::Io)?;
        let changed = adopted.take().is_some();
        if changed {
            self.target_revision.fetch_add(1, Ordering::SeqCst);
        }
        Ok(changed)
    }
    pub(crate) fn clear_adopted(&self) -> Result<(), Code> {
        self.clear_adopted_if_any().map(|_| ())
    }
    pub fn new(home: PathBuf, app_config_dir: PathBuf, ownership: Arc<dyn CoreOwnership>) -> Self {
        Self {
            home,
            app_config_dir: app_config_dir.clone(),
            executable: std::env::current_exe().ok(),
            path: app_config_dir.join("gui-settings.json"),
            ownership,
            lock: Mutex::new(()),
            adopted: Mutex::new(None),
            observed: Mutex::new(None),
            quit_observed: Mutex::new(None),
            target_revision: AtomicU64::new(0),
            identity_transition: Mutex::new(None),
            operation: AtomicBool::new(false),
            #[cfg(debug_assertions)]
            trial: None,
            #[cfg(debug_assertions)]
            lifecycle: None,
            #[cfg(debug_assertions)]
            lifecycle_requested: crate::lifecycle_probe::requested(),
            #[cfg(debug_assertions)]
            privacy: None,
        }
    }
    pub fn with_executable(mut self, executable: PathBuf) -> Self {
        self.executable = Some(executable);
        self
    }
    fn effective_router(&self, settings: &Settings) -> Result<PathBuf, Code> {
        crate::core::binary::resolve(
            settings.router_source,
            &settings.router_path,
            self.executable.as_deref().ok_or(Code::SettingsInvalid)?,
        )
    }
    #[cfg(debug_assertions)]
    pub fn with_trial(mut self, trial: Option<crate::c4_trial::Guard>) -> Self {
        self.trial = trial;
        self
    }
    #[cfg(debug_assertions)]
    pub fn with_lifecycle(mut self, guard: Option<crate::lifecycle_probe::Guard>) -> Self {
        self.lifecycle = guard;
        self
    }
    #[cfg(debug_assertions)]
    pub fn lifecycle(&self) -> Result<Option<&crate::lifecycle_probe::Guard>, Code> {
        if self.lifecycle_requested && self.lifecycle.is_none() {
            return Err(Code::SettingsInvalid);
        }
        if let Some(guard) = &self.lifecycle {
            guard.revalidate()?;
        }
        Ok(self.lifecycle.as_ref())
    }
    #[cfg(debug_assertions)]
    pub fn with_privacy(mut self, privacy: Option<crate::privacy_probe::Guard>) -> Self {
        self.privacy = privacy;
        self
    }
    #[cfg(debug_assertions)]
    pub(crate) fn c4_trial(&self) -> bool {
        self.trial.is_some()
    }
    #[cfg(debug_assertions)]
    pub(crate) fn privacy_trial(&self) -> bool {
        self.privacy.is_some()
    }
    fn guard_trial(&self, settings: &Settings) -> Result<(), Code> {
        #[cfg(debug_assertions)]
        if let Some(guard) = self.lifecycle()? {
            guard.settings(settings)?;
        }
        #[cfg(debug_assertions)]
        if let Some(guard) = &self.privacy {
            guard.settings(settings)?;
        }
        #[cfg(debug_assertions)]
        if let Some(guard) = &self.trial {
            guard.settings(settings)?;
        }
        #[cfg(not(debug_assertions))]
        let _ = settings;
        Ok(())
    }
    fn guard_location(&self) -> Result<(), Code> {
        #[cfg(debug_assertions)]
        if let Some(guard) = self.lifecycle()? {
            if self.home != guard.home()
                || self.path != guard.config_dir().join("gui-settings.json")
            {
                return Err(Code::SettingsInvalid);
            }
        }
        #[cfg(debug_assertions)]
        if let Some(guard) = &self.privacy {
            guard.location(&self.home, &self.path)?;
        }
        #[cfg(debug_assertions)]
        if let Some(guard) = &self.trial {
            guard.location(&self.home, &self.path)?;
        }
        Ok(())
    }
    pub fn get(&self) -> Result<Settings, Code> {
        Ok(self.capture()?.0)
    }
    /// Load the persisted settings and overlay exactly one authority
    /// observation. The returned observation is the one that shaped the
    /// returned fields, so a renderer edit basis never pairs fresh fields with
    /// a revision remembered from an earlier read.
    fn capture(&self) -> Result<(Settings, Option<AuthorityObservation>), Code> {
        self.capture_with(false)
    }
    /// `quit` selects the quit-owned observation: still exactly one overlay and
    /// one recorded revision, but `observe_quit` never recovers authority or
    /// spawns a manager while the GUI is exiting.
    fn capture_with(&self, quit: bool) -> Result<(Settings, Option<AuthorityObservation>), Code> {
        // Never hold the settings mutex across manager IPC. Load/validate first,
        // then overlay the cross-GUI authority.
        let mut settings = {
            let _lock = self.lock.lock().map_err(|_| Code::Io)?;
            let settings = self.load()?;
            self.guard_trial(&settings)?;
            settings.validate()?;
            settings
        };
        #[cfg(debug_assertions)]
        if self.privacy.is_some() {
            return Ok((settings, None));
        }
        let observation = if quit {
            self.ownership.observe_quit()
        } else {
            self.ownership.observe()
        };
        let captured = match observation {
            Ok(Some(authority)) => {
                if let Some(target) = &authority.target {
                    apply_launch_target(&mut settings, target);
                }
                self.reconcile_adopted(authority.target.as_ref())?;
                let slot = if quit {
                    &self.quit_observed
                } else {
                    &self.observed
                };
                *slot.lock().map_err(|_| Code::Io)? = Some(authority.clone());
                Some(authority)
            }
            Ok(None) => None,
            Err(_) => {
                // Reads may fall back to the last observation, but mutations use
                // `observe` directly and fail closed while authority is unknown.
                // The fallback is one observation too: the fields below are
                // overlaid with the same target whose revision is returned.
                let slot = if quit {
                    &self.quit_observed
                } else {
                    &self.observed
                };
                let observed = slot.lock().map_err(|_| Code::Io)?.clone();
                if let Some(target) = observed.as_ref().and_then(|value| value.target.as_ref()) {
                    apply_launch_target(&mut settings, target);
                }
                observed
            }
        };
        Ok((settings, captured))
    }
    fn reconcile_adopted(&self, target: Option<&crate::manager::LaunchTarget>) -> Result<(), Code> {
        let mut adopted = self.adopted.lock().map_err(|_| Code::Io)?;
        let stale = match (adopted.as_ref(), target) {
            (Some(paths), Some(target)) => {
                paths.config != std::path::Path::new(&target.config_path)
                    || paths.state != std::path::Path::new(&target.state_dir)
            }
            (Some(_), None) => false,
            (None, _) => false,
        };
        if stale {
            *adopted = None;
            self.target_revision.fetch_add(1, Ordering::SeqCst);
        }
        drop(adopted);
        if stale {
            self.notify_identity_transition();
        }
        Ok(())
    }
    fn load(&self) -> Result<Settings, Code> {
        self.guard_location()?;
        #[cfg(debug_assertions)]
        if let Some(guard) = &self.privacy {
            return serde_json::from_slice(
                &guard
                    .read(&self.path, 65536)
                    .map_err(|_| Code::SettingsInvalid)?,
            )
            .map_err(|_| Code::SettingsInvalid);
        }
        #[cfg(debug_assertions)]
        if let Some(guard) = &self.trial {
            return match guard.read(&self.path, 64 * 1024) {
                Ok(raw) => serde_json::from_slice(&raw).map_err(|_| Code::SettingsInvalid),
                Err(e) if e.kind() == std::io::ErrorKind::NotFound => {
                    Ok(Settings::defaults(&self.home))
                }
                Err(_) => Err(Code::SettingsInvalid),
            };
        }
        let file = match crate::paths::open_private(&self.path) {
            Ok(file) => file,
            Err(e) if e.kind() == std::io::ErrorKind::NotFound => {
                return Ok(Settings::defaults(&self.home))
            }
            Err(_) => return Err(Code::SettingsInvalid),
        };
        let mut raw = Vec::new();
        file.take(64 * 1024 + 1)
            .read_to_end(&mut raw)
            .map_err(|_| Code::SettingsInvalid)?;
        if raw.len() > 64 * 1024 {
            return Err(Code::SettingsInvalid);
        }
        // Ownership comparison needs safe fields, not still-valid old filesystem targets.
        serde_json::from_slice(&raw).map_err(|_| Code::SettingsInvalid)
    }
    pub fn core_paths(&self) -> Result<crate::paths::CorePaths, Code> {
        #[cfg(debug_assertions)]
        if self.privacy.is_some() {
            return self.paths_for(&self.get()?);
        }
        let settings = self.get()?;
        self.paths_from(&settings)
    }
    /// Quit-owned paths read: one observation that never recovers authority, so
    /// exiting cannot spawn a manager just to resolve its own captured paths.
    pub(crate) fn quit_core_paths(&self) -> Result<crate::paths::CorePaths, Code> {
        let (settings, _) = self.capture_with(true)?;
        self.paths_from(&settings)
    }
    fn paths_from(&self, settings: &Settings) -> Result<crate::paths::CorePaths, Code> {
        let configured = self.paths_for(settings)?;
        // Do not hold the adopted guard across the branch: reconciliation below
        // may need to clear it, and Rust 2021 keeps an `if let` scrutinee guard
        // alive for the whole branch body.
        let adopted = self.adopted.lock().map_err(|_| Code::Io)?.clone();
        if let Some(paths) = adopted {
            // With no authoritative target, a live discovery adoption is the
            // authority even when the compatibility JSON is stale. A target
            // observed by `get` already invalidated a mismatching adoption.
            return Ok(paths);
        }
        Ok(configured)
    }
    /// The persisted selection before manager launch-target overlay. This keeps
    /// "default paths" distinct from an approved target that was already
    /// persisted by a previous configure.
    pub(crate) fn selected_settings(&self) -> Result<Settings, Code> {
        let _lock = self.lock.lock().map_err(|_| Code::Io)?;
        let settings = self.load()?;
        self.guard_trial(&settings)?;
        settings.validate()?;
        Ok(settings)
    }

    /// Proof reads never hold the shared data mutex during local file I/O.
    /// Saves atomically persist a complete file, so this captures either old or
    /// new validated settings; the verifier re-captures after its HTTP read.
    pub(crate) fn selected_settings_for_proof(&self) -> Result<Settings, Code> {
        let settings = self.load()?;
        self.guard_trial(&settings)?;
        settings.validate()?;
        Ok(settings)
    }

    fn lightweight_mode_path(&self) -> Result<PathBuf, Code> {
        // C4 and privacy trials don't provision this file; neither IPC nor
        // window close should follow a replaced trial directory to user state.
        #[cfg(debug_assertions)]
        if self.trial.is_some() || self.privacy.is_some() {
            return Err(Code::SettingsInvalid);
        }
        Ok(self.app_config_dir.join(LIGHTWEIGHT_MODE_FILE))
    }

    fn opencode_target_path_file(&self) -> Result<PathBuf, Code> {
        #[cfg(debug_assertions)]
        if self.trial.is_some() || self.privacy.is_some() {
            return Err(Code::SettingsInvalid);
        }
        Ok(self.app_config_dir.join(OPENCODE_TARGET_FILE))
    }

    /// The last explicitly chosen OpenCode file. A missing file is "not chosen
    /// yet"; an invalid or non-private record is refused instead of falling
    /// back to the default path.
    pub(crate) fn opencode_target_path(&self) -> Result<Option<PathBuf>, Code> {
        // Trials keep their file choice in memory only: their private fixture
        // directories never provision this preference.
        #[cfg(debug_assertions)]
        if self.trial.is_some() || self.privacy.is_some() {
            return Ok(None);
        }
        let path = self.opencode_target_path_file()?;
        let file = match crate::paths::open_private(&path) {
            Ok(file) => file,
            Err(error) if error.kind() == std::io::ErrorKind::NotFound => return Ok(None),
            Err(_) => return Err(Code::SettingsInvalid),
        };
        let mut raw = Vec::new();
        file.take((OPENCODE_TARGET_LIMIT + 1) as u64)
            .read_to_end(&mut raw)
            .map_err(|_| Code::SettingsInvalid)?;
        if raw.len() > OPENCODE_TARGET_LIMIT {
            return Err(Code::SettingsInvalid);
        }
        let stored: StoredOpenCodeTarget =
            serde_json::from_slice(&raw).map_err(|_| Code::SettingsInvalid)?;
        let target = PathBuf::from(stored.path);
        if !valid_opencode_target(&target) {
            return Err(Code::SettingsInvalid);
        }
        Ok(Some(target))
    }

    /// Persist an explicit choice with the same atomic private replace as the
    /// other GUI-local preferences. It is independent of route/Settings saves,
    /// so a settings edit cannot silently forget the chosen OpenCode file.
    pub(crate) fn set_opencode_target_path(&self, path: &Path) -> Result<(), Code> {
        if !valid_opencode_target(path) {
            return Err(Code::SettingsInvalid);
        }
        #[cfg(debug_assertions)]
        if self.trial.is_some() || self.privacy.is_some() {
            return Ok(());
        }
        let stored = StoredOpenCodeTarget {
            path: path.to_string_lossy().into_owned(),
        };
        let raw = serde_json::to_vec(&stored).map_err(|_| Code::SettingsInvalid)?;
        let target = self.opencode_target_path_file()?;
        let parent = target.parent().ok_or(Code::SettingsInvalid)?;
        fs::create_dir_all(parent).map_err(|_| Code::Io)?;
        let mut temp = tempfile::NamedTempFile::new_in(parent).map_err(|_| Code::Io)?;
        temp.as_file()
            .set_permissions(fs::Permissions::from_mode(0o600))
            .map_err(|_| Code::Io)?;
        temp.write_all(&raw).map_err(|_| Code::Io)?;
        temp.as_file().sync_all().map_err(|_| Code::Io)?;
        temp.persist(&target).map_err(|_| Code::Io)?;
        Ok(())
    }

    /// The GUI-local close preference. This reads only its dedicated private
    /// file: no settings lock, operation reservation, router resolution or
    /// manager observation, so it stays available while the shared settings or
    /// Core are invalid or busy. A missing file is the default (`false`).
    pub(crate) fn lightweight_mode(&self) -> Result<bool, Code> {
        let file = match crate::paths::open_private(&self.lightweight_mode_path()?) {
            Ok(file) => file,
            Err(e) if e.kind() == std::io::ErrorKind::NotFound => return Ok(false),
            Err(_) => return Err(Code::SettingsInvalid),
        };
        let mut raw = Vec::new();
        file.take((LIGHTWEIGHT_MODE_LIMIT + 1) as u64)
            .read_to_end(&mut raw)
            .map_err(|_| Code::SettingsInvalid)?;
        if raw.len() > LIGHTWEIGHT_MODE_LIMIT {
            return Err(Code::SettingsInvalid);
        }
        serde_json::from_slice(&raw).map_err(|_| Code::SettingsInvalid)
    }

    /// Persist the dedicated preference with the same atomic private replace as
    /// the shared settings cache, but without its lock or operation
    /// reservation: the two files are independent, so neither save can
    /// overwrite or block the other.
    pub(crate) fn set_lightweight_mode(&self, enabled: bool) -> Result<bool, Code> {
        let path = self.lightweight_mode_path()?;
        let parent = path.parent().ok_or(Code::SettingsInvalid)?;
        fs::create_dir_all(parent).map_err(|_| Code::Io)?;
        let mut temp = tempfile::NamedTempFile::new_in(parent).map_err(|_| Code::Io)?;
        temp.as_file()
            .set_permissions(fs::Permissions::from_mode(0o600))
            .map_err(|_| Code::Io)?;
        temp.write_all(if enabled { b"true" } else { b"false" })
            .map_err(|_| Code::Io)?;
        temp.as_file().sync_all().map_err(|_| Code::Io)?;
        temp.persist(&path).map_err(|_| Code::Io)?;
        Ok(enabled)
    }

    #[cfg(test)]
    pub fn observed_revision(&self) -> Option<crate::manager::Revision> {
        self.observed
            .lock()
            .ok()
            .and_then(|value| value.as_ref().map(|value| value.revision.clone()))
    }

    pub fn view(&self) -> Result<SettingsView, Code> {
        // Both halves of the edit basis come from the same captured
        // observation. Rereading `observed` here would let a concurrent read
        // swap in a newer revision while keeping these fields.
        let (settings, captured) = self.capture()?;
        Ok(SettingsView {
            settings,
            authority_revision: captured.map(|value| value.revision.as_str().to_owned()),
        })
    }

    pub(crate) fn runtime_settings(&self) -> Result<Settings, Code> {
        let settings = self.get()?;
        let observed = self.observed.lock().map_err(|_| Code::Io)?.clone();
        self.runtime_settings_from(settings, observed)
    }

    /// Quit target preparation reuses the quit-owned observation captured with
    /// `quit_core_paths`; it never reads authority a second time.
    pub(crate) fn quit_runtime_settings(&self) -> Result<Settings, Code> {
        let settings = self.selected_settings()?;
        let observed = self.quit_observed.lock().map_err(|_| Code::Io)?.clone();
        self.runtime_settings_from(settings, observed)
    }

    fn runtime_settings_from(
        &self,
        mut settings: Settings,
        observed: Option<AuthorityObservation>,
    ) -> Result<Settings, Code> {
        if let Some(target) = observed.and_then(|value| value.target) {
            if target.source == "bundled" || target.source == "custom" {
                settings.router_source = if target.source == "bundled" {
                    RouterSource::Bundled
                } else {
                    RouterSource::Custom
                };
                settings.router_path = self
                    .ownership
                    .candidate_path(&target.candidate_id)
                    .ok_or(Code::SettingsInvalid)?
                    .to_string_lossy()
                    .into_owned();
            }
            let adopted = self.adopted.lock().map_err(|_| Code::Io)?.clone();
            if let Some(paths) = adopted {
                if paths.config == std::path::Path::new(&target.config_path)
                    && paths.state == std::path::Path::new(&target.state_dir)
                {
                    settings.config_path = Some(paths.config.to_string_lossy().into_owned());
                    settings.state_dir = Some(paths.state.to_string_lossy().into_owned());
                } else if self.clear_adopted_if_any()? {
                    self.notify_identity_transition();
                }
            }
        } else {
            settings.router_path = self
                .effective_router(&settings)?
                .to_string_lossy()
                .into_owned();
            let adopted = self.adopted.lock().map_err(|_| Code::Io)?.clone();
            if let Some(paths) = adopted {
                settings.config_path = Some(paths.config.to_string_lossy().into_owned());
                settings.state_dir = Some(paths.state.to_string_lossy().into_owned());
            }
        }
        self.guard_trial(&settings)?;
        settings.validate()?;
        Ok(settings)
    }
    pub(crate) fn paths_for(&self, settings: &Settings) -> Result<crate::paths::CorePaths, Code> {
        self.guard_trial(settings)?;
        let paths = crate::paths::resolve(&self.home, settings)?;
        #[cfg(debug_assertions)]
        let paths = crate::paths::CorePaths {
            trial: self.trial.clone(),
            lifecycle: self.lifecycle()?.cloned(),
            privacy: self.privacy.clone(),
            ..paths
        };
        Ok(paths)
    }
    pub fn inspect(&self) -> Result<SettingsStatus, Code> {
        let paths = self.core_paths()?;
        let (control_addr, config_error) = match paths.control_addr() {
            Ok(addr) => (Some(addr), None),
            Err(code) => (None, Some(code)),
        };
        let token = match paths.read_token() {
            Ok(_) => TokenStatus::Ok,
            Err(Code::TokenMissing) => TokenStatus::Missing,
            Err(_) => TokenStatus::Invalid,
        };
        let settings = self.get()?;
        let effective = self.effective_router(&settings).ok();
        Ok(SettingsStatus {
            app_source: self
                .ownership
                .app_source()
                .and_then(|path| path.into_os_string().into_string().ok()),
            router_source: settings.router_source,
            router_available: effective.is_some(),
            effective_router_path: effective.map(|p| p.to_string_lossy().into_owned()),
            config_path: paths.config.to_string_lossy().into_owned(),
            state_dir: paths.state.to_string_lossy().into_owned(),
            control_addr,
            config_error,
            token,
        })
    }
    #[cfg(test)]
    pub fn set(&self, next: Settings) -> Result<(), ManagerError> {
        self.set_with_revision(next, None)
    }

    /// `expected_revision` is captured by the renderer when the edit snapshot is
    /// loaded. Background reads may update observations, but they must never
    /// rebase this submitted edit onto a newer manager revision.
    pub fn set_with_revision(
        &self,
        next: Settings,
        expected_revision: Option<crate::manager::Revision>,
    ) -> Result<(), ManagerError> {
        #[cfg(debug_assertions)]
        if self.privacy.is_some() {
            return Err(Code::SettingsInvalid.into());
        }
        let _operation = self.reserve().map_err(ManagerError::from)?;
        self.guard_location().map_err(ManagerError::from)?;
        self.guard_trial(&next).map_err(ManagerError::from)?;
        next.validate().map_err(ManagerError::from)?;
        let mut previous = {
            let _lock = self.lock.lock().map_err(|_| Code::Io)?;
            self.load().map_err(ManagerError::from)?
        };
        // Recovery belongs to this explicit save, before its first authority
        // read. The previously captured expected revision is never replaced.
        self.ownership.prepare_mutation()?;
        // Connectivity and the exact cross-GUI target are observed now, but the
        // expected revision stays the one this GUI previously observed.
        let authority = self.ownership.observe()?;
        if let Some(target) = authority.as_ref().and_then(|value| value.target.as_ref()) {
            apply_launch_target(&mut previous, target);
        }
        let target_changed =
            previous.config_path != next.config_path || previous.state_dir != next.state_dir;
        let expected = expected_revision.or_else(|| {
            let observed = self.observed.lock().ok()?;
            observed
                .as_ref()
                .map(|value| value.revision.clone())
                .or_else(|| authority.as_ref().map(|value| value.revision.clone()))
        });
        self.ownership.with_running(&mut |running| {
            if running && target_changed {
                return Err(Code::SettingsInvalid.into());
            }
            Ok(())
        })?;
        // A manager transaction is acknowledged before the compatibility cache
        // is rewritten. A later cache failure is reported; reads re-overlay the
        // authoritative launch_target and never roll back through stale JSON.
        self.ownership
            .configure(expected.as_ref(), &previous, &next)?;
        let write = {
            let _lock = self.lock.lock().map_err(|_| Code::Io)?;
            (|| -> Result<(), Code> {
                let parent = self.path.parent().ok_or(Code::SettingsInvalid)?;
                fs::create_dir_all(parent).map_err(|_| Code::Io)?;
                let mut temp = tempfile::NamedTempFile::new_in(parent).map_err(|_| Code::Io)?;
                temp.as_file()
                    .set_permissions(fs::Permissions::from_mode(0o600))
                    .map_err(|_| Code::Io)?;
                let raw = serde_json::to_vec(&next).map_err(|_| Code::SettingsInvalid)?;
                temp.write_all(&raw).map_err(|_| Code::Io)?;
                temp.as_file().sync_all().map_err(|_| Code::Io)?;
                temp.persist(&self.path).map_err(|_| Code::Io)?;
                if target_changed {
                    self.clear_adopted()?;
                }
                Ok(())
            })()
        };
        // The manager transaction is already committed. On any cache-write
        // failure, report it and refresh the authority observation instead of
        // pretending the old JSON can roll the committed target back.
        if let Err(code) = write {
            if let Ok(Some(authority)) = self.ownership.observe() {
                *self.observed.lock().map_err(|_| Code::Io)? = Some(authority);
            }
            return Err(code.into());
        }
        if target_changed {
            // Notify after the ownership/settings locks are released: listeners
            // only invalidate native export authority and must not re-enter a
            // half-written settings target.
            self.notify_identity_transition();
        }
        if let Ok(Some(authority)) = self.ownership.observe() {
            *self.observed.lock().map_err(|_| Code::Io)? = Some(authority);
        }
        Ok(())
    }
}

#[tauri::command]
pub async fn settings_get(app: tauri::AppHandle) -> Result<SettingsView, Code> {
    use tauri::Manager;
    tauri::async_runtime::spawn_blocking(move || app.state::<Arc<SettingsStore>>().view())
        .await
        .map_err(|_| Code::Io)?
}

#[tauri::command(rename_all = "snake_case")]
pub async fn settings_set(
    settings: serde_json::Value,
    expected_revision: Option<crate::manager::Revision>,
    app: tauri::AppHandle,
) -> Result<(), ManagerError> {
    use tauri::Manager;
    tauri::async_runtime::spawn_blocking(move || {
        app.state::<Arc<SettingsStore>>().set_with_revision(
            serde_json::from_value(settings).map_err(|_| Code::SettingsInvalid)?,
            expected_revision,
        )
    })
    .await
    .map_err(|_| Code::Io)?
}

#[tauri::command]
pub async fn settings_get_lightweight_mode(app: tauri::AppHandle) -> Result<bool, Code> {
    use tauri::Manager;
    tauri::async_runtime::spawn_blocking(move || {
        app.state::<Arc<SettingsStore>>().lightweight_mode()
    })
    .await
    .map_err(|_| Code::Io)?
}

#[tauri::command]
pub async fn settings_set_lightweight_mode(
    enabled: bool,
    app: tauri::AppHandle,
) -> Result<bool, Code> {
    use tauri::Manager;
    tauri::async_runtime::spawn_blocking(move || {
        app.state::<Arc<SettingsStore>>()
            .set_lightweight_mode(enabled)
    })
    .await
    .map_err(|_| Code::Io)?
}

#[tauri::command]
pub async fn settings_inspect(app: tauri::AppHandle) -> Result<SettingsStatus, Code> {
    use tauri::Manager;
    tauri::async_runtime::spawn_blocking(move || app.state::<Arc<SettingsStore>>().inspect())
        .await
        .map_err(|_| Code::Io)?
}

#[cfg(test)]
mod tests {
    use super::*;
    #[test]
    fn step2_settings_proof_persisted_read_does_not_wait_for_settings_mutex() {
        let home = tempfile::tempdir().unwrap();
        let store = Arc::new(SettingsStore::new(
            home.path().into(),
            home.path().join("gui"),
            Arc::new(Owned(Mutex::new(false))),
        ));
        let guard = store.lock.lock().unwrap();
        let capture = store.clone();
        let (send, receive) = std::sync::mpsc::channel();
        let worker =
            std::thread::spawn(move || send.send(capture.selected_settings_for_proof()).unwrap());
        let observation = receive.recv_timeout(std::time::Duration::from_millis(100));
        drop(guard);
        worker.join().unwrap();
        assert!(
            observation.is_ok(),
            "proof-only persisted read never waits on the settings-data mutex"
        );
        assert_eq!(
            observation.unwrap().unwrap(),
            Settings::defaults(home.path())
        );
    }

    #[test]
    fn auto_start_is_opt_in_legacy_compatible_and_strict() {
        let legacy = r#"{"router_path":"","config_path":null,"state_dir":null}"#;
        let settings: Settings = serde_json::from_str(legacy).unwrap();
        assert_eq!(
            serde_json::to_value(&settings).unwrap()["auto_start_core"],
            false
        );
        let next =
            r#"{"router_path":"","config_path":null,"state_dir":null,"auto_start_core":true}"#;
        let settings: Settings = serde_json::from_str(next).unwrap();
        assert_eq!(
            serde_json::to_value(&settings).unwrap()["auto_start_core"],
            true
        );
        for extra in [
            r#""token":"secret""#,
            r#""auto_start_core":"true""#,
            r#""auto_start_core":true,"auto_start_core":false"#,
        ] {
            assert!(serde_json::from_str::<Settings>(&format!(
                "{},{} }}",
                &legacy[..legacy.len() - 1],
                extra
            ))
            .is_err());
        }
    }
    #[test]
    fn opencode_target_round_trips_as_a_private_preference() {
        let home = tempfile::tempdir().unwrap();
        let app = home.path().join("gui");
        let store = SettingsStore::new(
            home.path().into(),
            app.clone(),
            Arc::new(Owned(Mutex::new(false))),
        );
        assert_eq!(store.opencode_target_path(), Ok(None));
        let target = home.path().join("chosen/opencode.JSONC");
        store.set_opencode_target_path(&target).unwrap();
        assert_eq!(store.opencode_target_path(), Ok(Some(target.clone())));
        let path = app.join("gui-opencode-target.json");
        assert_eq!(fs::metadata(&path).unwrap().mode() & 0o7777, 0o600);
        assert!(
            !app.join("gui-settings.json").exists(),
            "the file choice never rewrites the route settings cache"
        );

        for invalid in [
            "relative/opencode.json",
            "/chosen/opencode.txt",
            "/chosen/../opencode.json",
        ] {
            assert_eq!(
                store.set_opencode_target_path(Path::new(invalid)),
                Err(Code::SettingsInvalid),
                "{invalid}"
            );
        }
        fs::write(&path, br#"{"path":"/chosen/secret.env"}"#).unwrap();
        fs::set_permissions(&path, fs::Permissions::from_mode(0o600)).unwrap();
        assert_eq!(store.opencode_target_path(), Err(Code::SettingsInvalid));
        fs::write(&path, b"{broken").unwrap();
        fs::set_permissions(&path, fs::Permissions::from_mode(0o600)).unwrap();
        assert_eq!(store.opencode_target_path(), Err(Code::SettingsInvalid));
        fs::set_permissions(&path, fs::Permissions::from_mode(0o644)).unwrap();
        assert_eq!(store.opencode_target_path(), Err(Code::SettingsInvalid));
    }

    #[test]
    fn lightweight_mode_defaults_off_and_persists_only_its_private_file() {
        let home = tempfile::tempdir().unwrap();
        let app = home.path().join("gui");
        let store = SettingsStore::new(
            home.path().into(),
            app.clone(),
            Arc::new(Owned(Mutex::new(false))),
        );
        assert_eq!(store.lightweight_mode(), Ok(false));
        assert!(!app.join("gui-settings.json").exists());
        assert_eq!(store.set_lightweight_mode(true), Ok(true));
        assert_eq!(store.lightweight_mode(), Ok(true));
        let path = app.join("gui-lightweight-mode.json");
        assert_eq!(fs::read(&path).unwrap(), b"true");
        assert_eq!(fs::metadata(&path).unwrap().mode() & 0o7777, 0o600);
        assert!(
            !app.join("gui-settings.json").exists(),
            "the dedicated preference never writes the shared settings cache"
        );
        let mut saved = store.selected_settings().unwrap();
        saved.auto_start_core = true;
        store.set(saved).unwrap();
        assert_eq!(
            store.lightweight_mode(),
            Ok(true),
            "a full settings save never rewrites the dedicated preference"
        );
        assert_eq!(store.set_lightweight_mode(false), Ok(false));
        assert_eq!(store.lightweight_mode(), Ok(false));
        assert_eq!(fs::read(&path).unwrap(), b"false");
    }

    #[test]
    fn lightweight_mode_file_is_private_and_strictly_boolean() {
        let home = tempfile::tempdir().unwrap();
        let app = home.path().join("gui");
        let store = SettingsStore::new(
            home.path().into(),
            app.clone(),
            Arc::new(Owned(Mutex::new(false))),
        );
        fs::create_dir_all(&app).unwrap();
        let path = app.join("gui-lightweight-mode.json");
        for raw in [
            &b"\"true\""[..],
            &b"1"[..],
            &b"{\"enabled\":true}"[..],
            &b"true false"[..],
        ] {
            fs::write(&path, raw).unwrap();
            fs::set_permissions(&path, fs::Permissions::from_mode(0o600)).unwrap();
            assert_eq!(
                store.lightweight_mode(),
                Err(Code::SettingsInvalid),
                "{raw:?}"
            );
        }
        fs::write(&path, b"true").unwrap();
        fs::set_permissions(&path, fs::Permissions::from_mode(0o644)).unwrap();
        assert_eq!(
            store.lightweight_mode(),
            Err(Code::SettingsInvalid),
            "non-private files are refused"
        );
        fs::set_permissions(&path, fs::Permissions::from_mode(0o600)).unwrap();
        assert_eq!(store.lightweight_mode(), Ok(true));
    }

    #[test]
    fn lightweight_mode_ignores_settings_identity_and_operation_reservation() {
        struct NoAuthority;
        impl CoreOwnership for NoAuthority {
            fn with_running(
                &self,
                _update: &mut dyn FnMut(bool) -> Result<(), ManagerError>,
            ) -> Result<(), ManagerError> {
                panic!("lightweight mode touched manager running state")
            }
            fn observe(&self) -> Result<Option<AuthorityObservation>, ManagerError> {
                panic!("lightweight mode observed manager authority")
            }
            fn prepare_mutation(&self) -> Result<(), ManagerError> {
                panic!("lightweight mode recovered manager authority")
            }
            fn configure(
                &self,
                _expected: Option<&crate::manager::Revision>,
                _previous: &Settings,
                _next: &Settings,
            ) -> Result<(), ManagerError> {
                panic!("lightweight mode ran a manager transaction")
            }
        }
        let home = tempfile::tempdir().unwrap();
        let app = home.path().join("gui");
        let store = SettingsStore::new(home.path().into(), app.clone(), Arc::new(NoAuthority));
        fs::create_dir_all(&app).unwrap();
        let settings_path = app.join("gui-settings.json");
        let shared =
            br#"{"router_path":"","config_path":null,"state_dir":null,"auto_start_core":true}"#;
        fs::write(&settings_path, shared).unwrap();
        fs::set_permissions(&settings_path, fs::Permissions::from_mode(0o600)).unwrap();
        let operation = store.reserve().unwrap();
        assert_eq!(store.lightweight_mode(), Ok(false));
        assert_eq!(store.set_lightweight_mode(true), Ok(true));
        assert!(
            store.reserve().is_err(),
            "the preference toggle must not take or release the shared reservation"
        );
        assert_eq!(fs::read(&settings_path).unwrap(), shared);
        drop(operation);
        assert_eq!(store.lightweight_mode(), Ok(true));
        fs::write(&settings_path, b"{broken").unwrap();
        assert_eq!(
            store.lightweight_mode(),
            Ok(true),
            "the close read stays available while the shared settings cache is invalid"
        );
    }
    use std::{
        fs,
        os::unix::fs::{symlink, MetadataExt},
        sync::{atomic::AtomicUsize, Mutex},
    };

    struct Owned(Mutex<bool>);
    impl CoreOwnership for Owned {
        fn with_running(
            &self,
            update: &mut dyn FnMut(bool) -> Result<(), ManagerError>,
        ) -> Result<(), ManagerError> {
            let running = self.0.lock().unwrap();
            update(*running)
        }
    }

    /// Hands out one scripted observation per call and records how many the
    /// store consumed. A test that over-observes panics instead of silently
    /// re-observing through a second read.
    struct Scripted(Mutex<Vec<Option<AuthorityObservation>>>, Mutex<usize>);
    impl CoreOwnership for Scripted {
        fn with_running(
            &self,
            update: &mut dyn FnMut(bool) -> Result<(), ManagerError>,
        ) -> Result<(), ManagerError> {
            update(false)
        }
        fn observe(&self) -> Result<Option<AuthorityObservation>, ManagerError> {
            *self.1.lock().unwrap() += 1;
            let mut script = self.0.lock().unwrap();
            assert!(!script.is_empty(), "settings store over-observed its owner");
            Ok(script.remove(0))
        }
    }

    fn observation(revision: u64, config: &str) -> AuthorityObservation {
        AuthorityObservation {
            revision: crate::manager::Revision::from_u64(revision),
            target: Some(crate::manager::LaunchTarget {
                config_path: config.to_owned(),
                state_dir: config.replace("config.toml", "state"),
                source: "bundled".into(),
                candidate_id: format!("candidate-{revision}"),
            }),
        }
    }

    /// A manager-observed target change must invalidate the adopted paths and
    /// notify native export authority; otherwise a stale snapshot epoch could
    /// remain usable after the current target was replaced.
    #[test]
    fn observed_target_change_invalidates_adopted_authority() {
        let home = tempfile::tempdir().unwrap();
        let first = observation(1, "/observed/a/config.toml");
        let second = observation(2, "/observed/b/config.toml");
        let owner = Arc::new(Scripted(
            Mutex::new(vec![Some(first.clone()), Some(second.clone())]),
            Mutex::new(0),
        ));
        let store = SettingsStore::new(home.path().into(), home.path().join("gui"), owner);
        let first_target = first.target.as_ref().unwrap();
        store
            .adopt(
                PathBuf::from(&first_target.config_path),
                PathBuf::from(&first_target.state_dir),
            )
            .unwrap();
        let changes = Arc::new(AtomicUsize::new(0));
        let observed = changes.clone();
        store.set_identity_transition_observer(Arc::new(move || {
            observed.fetch_add(1, Ordering::SeqCst);
        }));
        let settings = store.get().unwrap();
        let second_target = second.target.as_ref().unwrap();
        assert_eq!(
            settings.config_path.as_deref(),
            Some(second_target.config_path.as_str())
        );
        assert_eq!(changes.load(Ordering::SeqCst), 1);
    }

    /// The renderer edit basis is exactly one captured observation: the
    /// settings fields and the authority revision must both come from it.
    /// A later "no authority" observation may not inherit the earlier
    /// revision, and the view may not observe twice to fill either half.
    #[test]
    fn task9r3_settings_view_one_observation() {
        let home = tempfile::tempdir().unwrap();
        let owner = Arc::new(Scripted(
            Mutex::new(vec![Some(observation(7, "/observed/a/config.toml")), None]),
            Mutex::new(0),
        ));
        let store = SettingsStore::new(home.path().into(), home.path().join("gui"), owner.clone());
        let first = store.view().unwrap();
        assert_eq!(first.authority_revision.as_deref(), Some("7"));
        assert_eq!(
            first.settings.config_path.as_deref(),
            Some("/observed/a/config.toml")
        );
        assert_eq!(
            first.settings.state_dir.as_deref(),
            Some("/observed/a/state")
        );
        let second = store.view().unwrap();
        assert_eq!(
            second.authority_revision, None,
            "the revision must describe the observation that produced the fields"
        );
        assert_eq!(second.settings.config_path, None);
        assert_eq!(second.settings.state_dir, None);
        assert_eq!(
            *owner.1.lock().unwrap(),
            2,
            "each view is one observation; it never rereads half a basis"
        );
    }

    #[test]
    fn defaults_keep_bundled_even_if_injected_home_has_a_custom_binary() {
        let home = tempfile::tempdir().unwrap();
        assert_eq!(Settings::defaults(home.path()).router_path, "");
        fs::create_dir_all(home.path().join(".local/bin")).unwrap();
        fs::write(home.path().join(".local/bin/router"), "fake").unwrap();
        assert_eq!(Settings::defaults(home.path()).router_path, "");
    }

    #[test]
    fn paths_reject_relative_tilde_parent_nul_and_wrong_existing_types() {
        let home = tempfile::tempdir().unwrap();
        let mut settings = Settings::defaults(home.path());
        assert_eq!(settings.validate(), Ok(()));
        for invalid in [
            "",
            "state",
            "../state",
            "~/state",
            "/tmp/../state",
            "/tmp/\0state",
        ] {
            settings.state_dir = Some(invalid.into());
            assert_eq!(
                settings.validate(),
                Err(Code::SettingsInvalid),
                "{invalid:?}"
            );
        }
        settings.state_dir = None;
        settings.router_path = home.path().to_str().unwrap().into();
        assert_eq!(settings.validate(), Err(Code::SettingsInvalid));
        settings.router_path.clear();
        settings.config_path = Some(home.path().to_str().unwrap().into());
        assert_eq!(settings.validate(), Err(Code::SettingsInvalid));
        let file = home.path().join("file");
        fs::write(&file, "fake").unwrap();
        settings.config_path = Some(file.to_str().unwrap().into());
        settings.state_dir = Some(file.to_str().unwrap().into());
        assert_eq!(settings.validate(), Err(Code::SettingsInvalid));
        settings.state_dir = Some(home.path().join("not-created").to_str().unwrap().into());
        assert_eq!(settings.validate(), Ok(()));
    }

    #[test]
    fn settings_atomic_private_replace_and_injected_owned_child_guard() {
        let home = tempfile::tempdir().unwrap();
        let app = home.path().join("gui");
        let guard = Arc::new(Owned(Mutex::new(false)));
        let store = SettingsStore::new(home.path().into(), app.clone(), guard.clone());
        let mut settings = store.get().unwrap();
        assert!(!app.exists());
        store.set(settings.clone()).unwrap();
        let path = app.join("gui-settings.json");
        assert_eq!(fs::metadata(&path).unwrap().mode() & 0o7777, 0o600);
        let old_handle = fs::File::open(&path).unwrap();
        let old_ino = old_handle.metadata().unwrap().ino();
        settings.config_path = Some(home.path().join("config").to_str().unwrap().into());
        store.set(settings.clone()).unwrap();
        assert_ne!(fs::metadata(&path).unwrap().ino(), old_ino);
        assert_eq!(store.get().unwrap(), settings);
        let json: serde_json::Value = serde_json::from_slice(&fs::read(&path).unwrap()).unwrap();
        assert_eq!(json.as_object().unwrap().len(), 5);
        assert_eq!(json["router_source"], "bundled");
        *guard.0.lock().unwrap() = true;
        let before = fs::read(&path).unwrap();
        let mut changed = settings.clone();
        changed.state_dir = Some(home.path().join("state").to_str().unwrap().into());
        assert_eq!(
            store.set(changed),
            Err(crate::manager::ManagerError::from(Code::SettingsInvalid))
        );
        let mut changed = settings.clone();
        changed.config_path = None;
        assert_eq!(
            store.set(changed),
            Err(crate::manager::ManagerError::from(Code::SettingsInvalid))
        );
        assert_eq!(fs::read(&path).unwrap(), before);
        assert_eq!(store.set(settings), Ok(()));
        assert_eq!(fs::read_dir(&app).unwrap().count(), 1);
    }

    #[test]
    fn invalid_old_targets_can_be_replaced_without_weakening_owned_child_guard() {
        for invalid in [
            "config_directory",
            "config_unresolvable",
            "state_file",
            "router_directory",
        ] {
            let home = tempfile::tempdir().unwrap();
            let guard = Arc::new(Owned(Mutex::new(false)));
            let store =
                SettingsStore::new(home.path().into(), home.path().join("gui"), guard.clone());
            let target = home.path().join("old-target");
            let old_path = target.to_str().unwrap().to_owned();
            let mut settings = Settings::defaults(home.path());
            match invalid {
                "state_file" => settings.state_dir = Some(old_path),
                "router_directory" => settings.router_path = old_path,
                _ => settings.config_path = Some(old_path),
            }
            store.set(settings.clone()).unwrap();
            match invalid {
                "config_unresolvable" => symlink(&target, &target).unwrap(),
                "state_file" => fs::write(&target, "fake").unwrap(),
                _ => fs::create_dir(&target).unwrap(),
            }
            assert_eq!(store.get(), Err(Code::SettingsInvalid));
            let next_path = home.path().join("replacement").to_str().unwrap().to_owned();
            match invalid {
                "state_file" => settings.state_dir = Some(next_path),
                "router_directory" => settings.router_path = next_path,
                _ => settings.config_path = Some(next_path),
            }
            let path = home.path().join("gui/gui-settings.json");
            let before = fs::read(&path).unwrap();
            *guard.0.lock().unwrap() = true;
            if invalid != "router_directory" {
                assert_eq!(
                    store.set(settings.clone()),
                    Err(crate::manager::ManagerError::from(Code::SettingsInvalid))
                );
                assert_eq!(fs::read(&path).unwrap(), before);
                *guard.0.lock().unwrap() = false;
            }
            assert_eq!(store.set(settings.clone()), Ok(()), "{invalid}");
            assert_eq!(store.get().unwrap(), settings);
            assert_eq!(fs::metadata(&path).unwrap().mode() & 0o7777, 0o600);
            let before = fs::read(&path).unwrap();
            settings.config_path = Some(home.path().to_str().unwrap().into());
            assert_eq!(
                store.set(settings),
                Err(crate::manager::ManagerError::from(Code::SettingsInvalid))
            );
            assert_eq!(fs::read(&path).unwrap(), before);
        }
    }

    #[test]
    fn malformed_settings_and_symlink_destinations_fail_closed() {
        let home = tempfile::tempdir().unwrap();
        let store = SettingsStore::new(
            home.path().into(),
            home.path().into(),
            Arc::new(crate::core::CoreManager::new(home.path().join("logs"))),
        );
        let path = home.path().join("gui-settings.json");
        for raw in [
            r#"{"router_path":"","config_path":null,"state_dir":null,"token":"SECRET"}"#,
            r#"{"router_path":"relative","config_path":null,"state_dir":null}"#,
            "not json",
        ] {
            fs::write(&path, raw).unwrap();
            fs::set_permissions(&path, fs::Permissions::from_mode(0o600)).unwrap();
            assert_eq!(store.get(), Err(Code::SettingsInvalid));
        }
        fs::remove_file(&path).unwrap();
        let other = home.path().join("other");
        fs::write(&other, "DO_NOT_TOUCH").unwrap();
        symlink(&other, &path).unwrap();
        assert_eq!(
            store.set(Settings::defaults(home.path())),
            Err(crate::manager::ManagerError::from(Code::SettingsInvalid))
        );
        assert_eq!(fs::read_to_string(&other).unwrap(), "DO_NOT_TOUCH");
        fs::remove_file(&path).unwrap();
        for (raw, mode) in [
            (
                r#"{"router_path":"","config_path":null,"state_dir":null}"#,
                0o644,
            ),
            ("not json", 0o600),
            (
                r#"{"router_path":"","config_path":null,"state_dir":null,"token":"SECRET"}"#,
                0o600,
            ),
        ] {
            fs::write(&path, raw).unwrap();
            fs::set_permissions(&path, fs::Permissions::from_mode(mode)).unwrap();
            assert_eq!(
                store.set(Settings::defaults(home.path())),
                Err(crate::manager::ManagerError::from(Code::SettingsInvalid))
            );
            assert_eq!(fs::read_to_string(&path).unwrap(), raw);
        }
    }

    #[test]
    fn inspection_returns_only_paths_address_safe_errors_and_token_status() {
        let home = tempfile::tempdir().unwrap();
        let store = SettingsStore::new(
            home.path().into(),
            home.path().join("gui"),
            Arc::new(crate::core::CoreManager::new(home.path().join("logs"))),
        );
        let paths = store.core_paths().unwrap();
        let status = store.inspect().unwrap();
        assert!(
            serde_json::to_value(&status)
                .unwrap()
                .get("app_source")
                .is_some(),
            "inspection must explicitly expose unavailable captured app metadata"
        );
        assert!(serde_json::to_value(&status).unwrap()["app_source"].is_null());
        assert_eq!(status.token, TokenStatus::Missing);
        assert_eq!(status.config_error, Some(Code::ConfigUnreadable));
        fs::create_dir_all(paths.config.parent().unwrap()).unwrap();
        fs::create_dir_all(&paths.state).unwrap();
        fs::write(
            &paths.config,
            "schema_version=4\n[server]\ncontrol_addr='127.0.0.1:18788'",
        )
        .unwrap();
        let token_path = paths.state.join("control-token");
        fs::write(&token_path, "INVALID_SECRET_SENTINEL").unwrap();
        fs::set_permissions(&token_path, fs::Permissions::from_mode(0o600)).unwrap();
        let status = store.inspect().unwrap();
        assert_eq!(status.token, TokenStatus::Invalid);
        assert_eq!(status.control_addr.as_deref(), Some("127.0.0.1:18788"));
        assert_eq!(status.config_error, None);
        fs::write(&token_path, "A".repeat(43)).unwrap();
        let status = store.inspect().unwrap();
        assert_eq!(status.token, TokenStatus::Ok);
        let json = serde_json::to_string(&status).unwrap();
        assert!(!json.contains(&"A".repeat(43)));
        assert!(!format!("{status:?}").contains("SECRET_SENTINEL"));
    }
}

#[cfg(test)]
mod bundled_settings_tests {
    use super::*;
    struct Idle;
    impl CoreOwnership for Idle {
        fn with_running(
            &self,
            update: &mut dyn FnMut(bool) -> Result<(), ManagerError>,
        ) -> Result<(), ManagerError> {
            update(false)
        }
    }
    #[test]
    fn bundled_legacy_selection_is_preserved_without_rewriting_json() {
        for (path, expected) in [("/custom/router", "custom"), ("", "bundled")] {
            let raw = serde_json::json!({"router_path":path,"config_path":null,"state_dir":null});
            let settings: Settings = serde_json::from_value(raw).unwrap();
            assert_eq!(
                serde_json::to_value(settings).unwrap()["router_source"],
                expected
            );
        }
    }
    #[test]
    fn bundled_default_does_not_probe_a_developer_home_binary() {
        let home = tempfile::tempdir().unwrap();
        fs::create_dir_all(home.path().join(".local/bin")).unwrap();
        fs::write(home.path().join(".local/bin/router"), b"custom").unwrap();
        let settings = Settings::defaults(home.path());
        assert_eq!(settings.router_path, "");
        assert_eq!(
            serde_json::to_value(settings).unwrap()["router_source"],
            "bundled"
        );
    }
    #[test]
    fn inspection_app_source_is_captured_metadata_independent_of_router_and_observation() {
        struct Metadata(PathBuf, std::sync::atomic::AtomicUsize);
        impl CoreOwnership for Metadata {
            fn app_source(&self) -> Option<PathBuf> {
                Some(self.0.clone())
            }
            fn observe(&self) -> Result<Option<AuthorityObservation>, ManagerError> {
                self.1.fetch_add(1, Ordering::SeqCst);
                Ok(None)
            }
            fn prepare_mutation(&self) -> Result<(), ManagerError> {
                panic!("metadata read recovered authority")
            }
            fn with_running(
                &self,
                _update: &mut dyn FnMut(bool) -> Result<(), ManagerError>,
            ) -> Result<(), ManagerError> {
                panic!("metadata read acquired mutation")
            }
        }
        let home = tempfile::tempdir().unwrap();
        let source = home.path().join("应用 新版.app");
        let owner = Arc::new(Metadata(
            source.clone(),
            std::sync::atomic::AtomicUsize::new(0),
        ));
        let store = SettingsStore::new(home.path().into(), home.path().join("gui"), owner.clone());
        let before = store.inspect().unwrap();
        assert_eq!(before.app_source.as_deref(), source.to_str());
        let observations = owner.1.load(Ordering::SeqCst);
        // The getter itself never inspects/revalidates the path or manager.
        assert_eq!(owner.app_source(), Some(source.clone()));
        assert_eq!(owner.1.load(Ordering::SeqCst), observations);
        let mut settings = Settings::defaults(home.path());
        settings.router_source = RouterSource::Custom;
        settings.router_path = home
            .path()
            .join("different-router")
            .to_str()
            .unwrap()
            .into();
        fs::create_dir_all(store.path.parent().unwrap()).unwrap();
        fs::write(&store.path, serde_json::to_vec(&settings).unwrap()).unwrap();
        fs::set_permissions(&store.path, fs::Permissions::from_mode(0o600)).unwrap();
        assert_eq!(store.inspect().unwrap().app_source, before.app_source);
        use std::os::unix::ffi::OsStringExt;
        let invalid = Arc::new(Metadata(
            PathBuf::from(std::ffi::OsString::from_vec(vec![b'/', 255])),
            std::sync::atomic::AtomicUsize::new(0),
        ));
        let other = SettingsStore::new(home.path().into(), home.path().join("other"), invalid);
        assert_eq!(other.inspect().unwrap().app_source, None);
    }

    #[test]
    fn bundled_runtime_resolution_is_never_persisted_and_inspection_tracks_availability() {
        let home = tempfile::tempdir().unwrap();
        let macos = home.path().join("应用 新版.app/Contents/MacOS");
        fs::create_dir_all(&macos).unwrap();
        let executable = macos.join("sluice-gui");
        fs::write(&executable, b"gui").unwrap();
        let core = macos.join("sluice");
        fs::write(&core, b"core").unwrap();
        fs::set_permissions(&core, fs::Permissions::from_mode(0o755)).unwrap();
        let store = SettingsStore::new(home.path().into(), home.path().join("gui"), Arc::new(Idle))
            .with_executable(executable);
        let saved = store.get().unwrap();
        store.set(saved.clone()).unwrap();
        assert_eq!(saved.router_path, "");
        assert_eq!(
            store.runtime_settings().unwrap().router_path,
            core.canonicalize().unwrap().to_str().unwrap()
        );
        assert!(store.inspect().unwrap().router_available);
        assert_eq!(store.get().unwrap().router_path, "");
        fs::remove_file(core).unwrap();
        assert!(!store.inspect().unwrap().router_available);
        assert_eq!(store.get().unwrap(), saved);
    }
    #[test]
    fn bundled_missing_binary_does_not_block_settings_or_reset_corruption() {
        let home = tempfile::tempdir().unwrap();
        let config = home.path().join("gui");
        let store = SettingsStore::new(home.path().into(), config.clone(), Arc::new(Idle));
        assert_eq!(
            serde_json::to_value(store.get().unwrap()).unwrap()["router_source"],
            "bundled"
        );
        fs::create_dir_all(&config).unwrap();
        let path = config.join("gui-settings.json");
        fs::write(&path, b"{broken").unwrap();
        fs::set_permissions(&path, fs::Permissions::from_mode(0o600)).unwrap();
        assert_eq!(store.get(), Err(Code::SettingsInvalid));
        assert_eq!(fs::read(path).unwrap(), b"{broken");
    }
}

#[cfg(all(test, debug_assertions))]
mod lifecycle_isolation_regression {
    use super::*;
    #[test]
    fn lifecycle_missing_guard_never_resolves_default_paths() {
        let root = tempfile::tempdir().unwrap();
        let mut store = SettingsStore::new(
            root.path().into(),
            root.path().join("gui"),
            Arc::new(crate::core::CoreManager::new(root.path().join("logs"))),
        );
        // Exercise the immutable request captured by the real constructor,
        // without mutating process-global environment during parallel tests.
        store.lifecycle_requested = true;
        let result = store.core_paths();
        assert_eq!(
            result,
            Err(Code::SettingsInvalid),
            "requested lifecycle entry must never fall through to ordinary config/state"
        );
    }
}
