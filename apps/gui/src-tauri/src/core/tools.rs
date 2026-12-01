use super::*;
use crate::opencode::Version;
use crate::{manager::bootstrap::PreparedCandidate, paths, settings::Settings};
use std::{
    os::unix::process::CommandExt,
    os::{fd::AsRawFd, unix::fs::MetadataExt},
    process::{Child, Command, Stdio},
};

const OUTPUT_LIMIT: usize = 256 * 1024;
const TOOL_TIMEOUT: Duration = Duration::from_secs(10);

#[derive(Clone, Copy)]
enum Tool {
    #[cfg(test)]
    Migrate,
    Integrate(Version),
}

impl CoreManager {
    pub fn migration_status(&self, store: &SettingsStore) -> Result<bool, Code> {
        if self
            .cached()
            .is_some_and(|status| status.core.running() || status.manual_stop.is_some())
        {
            return Ok(false);
        }
        if let Ok(status) = self.status() {
            if status.core.running() || status.manual_stop.is_some() {
                return Ok(false);
            }
        }
        let settings = store.runtime_settings()?;
        let paths = store.paths_for(&settings)?;
        let addr = match paths.legacy_control_addr() {
            Ok(addr) => addr,
            Err(Code::ConfigInvalid | Code::ConfigUnreadable) => return Ok(false),
            Err(code) => return Err(code),
        };
        Ok(!paths::listener_occupied(&addr)?)
    }

    pub fn migrate(&self, store: &SettingsStore) -> Result<(), ManagerError> {
        let _operation = store.reserve().map_err(ManagerError::from)?;
        let runtime = self.require_runtime().map_err(ManagerError::from)?;
        runtime.ensure_started()?;
        let status = self.status()?;
        if status.core.running()
            || status.core.protected_uncertainty()
            || status.manual_stop.is_some()
        {
            return Err(Code::CoreRunning.into());
        }
        let selected = store.selected_settings().map_err(ManagerError::from)?;
        let settings = store.runtime_settings().map_err(ManagerError::from)?;
        let paths = store.paths_for(&settings).map_err(ManagerError::from)?;
        let prepared = match settings.router_source {
            crate::settings::RouterSource::Custom => {
                let submitted = if selected.router_source == crate::settings::RouterSource::Custom {
                    &selected
                } else {
                    &settings
                };
                let revision =
                    crate::core::settings_revision(submitted).map_err(ManagerError::from)?;
                let registered =
                    runtime.register_custom(&submitted.router_path, revision, &status.revision)?;
                // The registration already completed: a conflicting or dropped
                // post-registration status read must still name the original
                // registration operation, and it must never fall through to a
                // configure/migrate of an unproven candidate.
                let completed_status = self
                    .status_at_revision(&registered.completed_revision)
                    .map_err(|error| {
                        crate::manager::recovery::bind_operation_error(
                            error,
                            &registered.operation_id,
                        )
                    })?;
                self.remember(&completed_status);
                PreparedCandidate {
                    candidate_id: registered.candidate.candidate_id,
                    status: completed_status,
                }
            }
            crate::settings::RouterSource::Bundled => {
                runtime.prepare_candidate(Some(&status.revision))?
            }
        };
        let candidate_id = prepared.candidate_id;
        let target = crate::manager::LaunchTarget {
            config_path: paths.config.to_string_lossy().into_owned(),
            state_dir: paths.state.to_string_lossy().into_owned(),
            source: match settings.router_source {
                crate::settings::RouterSource::Bundled => "bundled",
                crate::settings::RouterSource::Custom => "custom",
            }
            .into(),
            candidate_id: candidate_id.clone(),
        };
        let status = if prepared.status.launch_target.as_ref() != Some(&target) {
            runtime.configure_target_confirmed(prepared.status.revision, target)?
        } else {
            prepared.status
        };
        runtime.run_tool_confirmed(status.revision, "migrate", candidate_id)?;
        Ok(())
    }

    /// Read-only integrate_print from the captured manager target/version. The
    /// authority revision is re-read after the bounded command; a late result
    /// from a replaced target is never returned.
    pub(crate) fn integrate_reserved(
        &self,
        store: &SettingsStore,
        version: Version,
    ) -> Result<String, ManagerError> {
        // The owned C4 trial runs no manager; its Core is the verified external route below.
        #[cfg(debug_assertions)]
        if store.c4_trial() {
            let settings = store.runtime_settings().map_err(ManagerError::from)?;
            let paths = store.paths_for(&settings).map_err(ManagerError::from)?;
            return run(&settings, &paths, Tool::Integrate(version), TOOL_TIMEOUT)
                .map_err(ManagerError::from);
        }
        let status = self.status()?;
        let runtime = self.require_runtime()?;
        if let Some(target) = status.launch_target.clone() {
            if !crate::manager::code_token(&target.candidate_id) {
                return Err(Code::ConfigInvalid.into());
            }
            let (settings, paths, router) =
                if target.source == "bundled" || target.source == "custom" {
                    let candidate = runtime.candidate_for_id(Some(&target.candidate_id))?;
                    (
                        Settings {
                            router_source: crate::settings::RouterSource::Custom,
                            router_path: candidate.path.to_string_lossy().into_owned(),
                            config_path: Some(target.config_path.clone()),
                            state_dir: Some(target.state_dir.clone()),
                            auto_start_core: false,
                        },
                        crate::paths::CorePaths {
                            config: target.config_path.clone().into(),
                            state: target.state_dir.clone().into(),
                            verified: None,
                            #[cfg(debug_assertions)]
                            trial: None,
                            #[cfg(debug_assertions)]
                            lifecycle: store.lifecycle()?.cloned(),
                            #[cfg(debug_assertions)]
                            privacy: None,
                        },
                        candidate.path,
                    )
                } else {
                    let settings = store.runtime_settings().map_err(ManagerError::from)?;
                    let paths = store.paths_for(&settings).map_err(ManagerError::from)?;
                    let router = std::path::PathBuf::from(&settings.router_path);
                    (settings, paths, router)
                };
            if !router.is_absolute() {
                return Err(Code::ConfigInvalid.into());
            }
            let output = run(&settings, &paths, Tool::Integrate(version), TOOL_TIMEOUT)
                .map_err(ManagerError::from)?;
            let after = self.status()?;
            if after.revision != status.revision || after.launch_target.as_ref() != Some(&target) {
                return Err(Code::CoreRunning.into());
            }
            return Ok(output);
        }
        // Verified external/legacy Core keeps the existing read-only route; it
        // never gains manager ownership or force eligibility.
        let settings = store.runtime_settings().map_err(ManagerError::from)?;
        let paths = store.paths_for(&settings).map_err(ManagerError::from)?;
        run(&settings, &paths, Tool::Integrate(version), TOOL_TIMEOUT).map_err(ManagerError::from)
    }
}

fn run(
    settings: &Settings,
    paths: &paths::CorePaths,
    tool: Tool,
    timeout: Duration,
) -> Result<String, Code> {
    let child = spawn_tool(settings, paths, tool)?;
    finish_tool(child, timeout)
}

fn spawn_tool(settings: &Settings, paths: &paths::CorePaths, tool: Tool) -> Result<Child, Code> {
    let meta = fs::metadata(&settings.router_path).map_err(|_| Code::SettingsInvalid)?;
    if !std::path::Path::new(&settings.router_path).is_absolute()
        || !meta.is_file()
        || meta.mode() & 0o111 == 0
    {
        return Err(Code::SettingsInvalid);
    }
    #[cfg(debug_assertions)]
    if crate::lifecycle_probe::requested() {
        return Err(Code::Unsupported);
    }
    let mut command = Command::new(&settings.router_path);
    command
        .arg("--config")
        .arg(&paths.config)
        .arg("--state-dir")
        .arg(&paths.state);
    match tool {
        #[cfg(test)]
        Tool::Migrate => {
            command.arg("migrate");
        }
        Tool::Integrate(version) => {
            command.args(["integrate", "opencode", "--print"]);
            if version == Version::V2 {
                command.args(["--opencode-version", "2"]);
            }
        }
    }
    command
        .process_group(0)
        .stdin(Stdio::null())
        .stdout(Stdio::piped())
        .stderr(Stdio::null())
        .spawn()
        .map_err(|_| Code::Io)
}

fn finish_tool(mut child: Child, timeout: Duration) -> Result<String, Code> {
    let result = read_output(&mut child, timeout);
    // Own group only. Even an exited leader may have left descendants holding stdout open.
    unsafe {
        libc::kill(-(child.id() as i32), libc::SIGKILL);
    }
    let deadline = Instant::now() + Duration::from_secs(1);
    let status = loop {
        if let Some(status) = child.try_wait().map_err(|_| Code::Io)? {
            break status;
        }
        if Instant::now() >= deadline {
            return Err(Code::Timeout);
        }
        std::thread::sleep(Duration::from_millis(5));
    };
    let bytes = result?;
    if !status.success() {
        return Err(Code::Io);
    }
    String::from_utf8(bytes).map_err(|_| Code::Io)
}

fn read_output(child: &mut Child, timeout: Duration) -> Result<Vec<u8>, Code> {
    let mut stdout = child.stdout.take().ok_or(Code::Io)?;
    let fd = stdout.as_raw_fd();
    let flags = unsafe { libc::fcntl(fd, libc::F_GETFL) };
    if flags < 0 || unsafe { libc::fcntl(fd, libc::F_SETFL, flags | libc::O_NONBLOCK) } < 0 {
        return Err(Code::Io);
    }
    let deadline = Instant::now() + timeout;
    let mut bytes = Vec::new();
    let mut eof = false;
    loop {
        if Instant::now() >= deadline {
            return Err(Code::Timeout);
        }
        let mut buffer = [0u8; 8192];
        match stdout.read(&mut buffer) {
            Ok(0) => eof = true,
            Ok(n) => {
                if bytes.len() + n > OUTPUT_LIMIT {
                    return Err(Code::TooLarge);
                }
                bytes.extend_from_slice(&buffer[..n]);
            }
            Err(e) if e.kind() == std::io::ErrorKind::WouldBlock => {}
            Err(e) if e.kind() == std::io::ErrorKind::Interrupted => continue,
            Err(_) => return Err(Code::Io),
        }
        // WNOWAIT reserves the owned leader PID until group cleanup, including after exit.
        let mut info: libc::siginfo_t = unsafe { std::mem::zeroed() };
        if unsafe {
            libc::waitid(
                libc::P_PID,
                child.id(),
                &mut info,
                libc::WEXITED | libc::WNOHANG | libc::WNOWAIT,
            )
        } != 0
        {
            return Err(Code::Io);
        }
        if eof && info.si_pid != 0 {
            return Ok(bytes);
        }
        std::thread::sleep(Duration::from_millis(1));
    }
}

#[tauri::command]
pub async fn core_migration_status(app: tauri::AppHandle) -> Result<bool, Code> {
    tauri::async_runtime::spawn_blocking(move || {
        app.state::<Arc<CoreManager>>()
            .migration_status(&app.state::<Arc<SettingsStore>>())
    })
    .await
    .map_err(|_| Code::Io)?
}
#[tauri::command]
pub async fn core_migrate(app: tauri::AppHandle) -> Result<(), ManagerError> {
    tauri::async_runtime::spawn_blocking(move || {
        app.state::<Arc<CoreManager>>()
            .migrate(&app.state::<Arc<SettingsStore>>())
    })
    .await
    .map_err(|_| Code::Io)?
}
#[tauri::command]
pub async fn core_integrate(
    app: tauri::AppHandle,
    version: Option<Version>,
) -> Result<String, ManagerError> {
    tauri::async_runtime::spawn_blocking(move || {
        app.state::<Arc<CoreManager>>().integrate(
            &app.state::<Arc<SettingsStore>>(),
            version.unwrap_or_default(),
        )
    })
    .await
    .map_err(|_| Code::Io)?
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::os::unix::fs::PermissionsExt;

    fn script(dir: &std::path::Path, body: &str) -> Settings {
        let path = dir.join("fake-router");
        fs::write(&path, format!("#!/bin/sh\n{body}\n")).unwrap();
        fs::set_permissions(&path, fs::Permissions::from_mode(0o700)).unwrap();
        Settings {
            router_source: crate::settings::RouterSource::Custom,
            router_path: path.to_str().unwrap().into(),
            config_path: None,
            state_dir: None,
            auto_start_core: false,
        }
    }

    #[test]
    fn v2_integration_passes_an_explicit_version_to_the_configured_core() {
        let home = tempfile::tempdir().unwrap();
        let settings = script(home.path(), "printf '%s\\n' \"$@\"");
        let paths = paths::resolve(home.path(), &settings).unwrap();
        let output = run(
            &settings,
            &paths,
            Tool::Integrate(Version::V2),
            Duration::from_secs(2),
        )
        .unwrap();
        assert!(output.ends_with("integrate\nopencode\n--print\n--opencode-version\n2\n"));
        for invalid in ["null", "0", "\"v2\"", "\"3\""] {
            assert!(serde_json::from_str::<Version>(invalid).is_err());
        }
    }

    #[test]
    fn c3_cli_stdout_is_bounded_by_bytes_and_malformed_utf8_is_safe() {
        let home = tempfile::tempdir().unwrap();
        for (body, expected) in [
            ("printf '%*s' 262142 ''; printf é", Ok(262144)),
            ("printf '%*s' 262142 ''; printf éx", Err(Code::TooLarge)),
            ("printf '\\377'", Err(Code::Io)),
            ("printf SECRET; printf SECRET >&2; exit 1", Err(Code::Io)),
        ] {
            let settings = script(home.path(), body);
            let paths = paths::resolve(home.path(), &settings).unwrap();
            assert_eq!(
                run(
                    &settings,
                    &paths,
                    Tool::Integrate(Version::V1),
                    Duration::from_secs(2)
                )
                .map(|s| s.len()),
                expected
            );
        }
    }

    #[test]
    fn c3_cli_timeout_kills_only_its_group_and_reaps_the_owned_leader() {
        let home = tempfile::tempdir().unwrap();
        // Descendant inherits stdout even after the leader exits; no reader thread may hang.
        let settings = script(
            home.path(),
            "sleep 0.2; printf '%s' \"$$\" > \"$0.pid.tmp\"; /bin/mv \"$0.pid.tmp\" \"$0.pid\"; sleep 5 & exit 0",
        );
        let paths = paths::resolve(home.path(), &settings).unwrap();
        let child = spawn_tool(&settings, &paths, Tool::Integrate(Version::V1)).unwrap();
        let leader = child.id() as i32;
        // Establish the descendant/leader state this test exercises. Startup
        // scheduling is separate from the unchanged 100ms output deadline.
        let ready_deadline = Instant::now() + Duration::from_secs(2);
        let pid = loop {
            if let Ok(raw) = fs::read_to_string(home.path().join("fake-router.pid")) {
                if let Ok(pid) = raw.parse::<i32>() {
                    // Observe exit without reaping: the leader PID stays
                    // reserved while its descendant still owns stdout.
                    let mut info: libc::siginfo_t = unsafe { std::mem::zeroed() };
                    if unsafe {
                        libc::waitid(
                            libc::P_PID,
                            child.id(),
                            &mut info,
                            libc::WEXITED | libc::WNOHANG | libc::WNOWAIT,
                        )
                    } == 0
                        && info.si_pid == leader
                    {
                        break Some(pid);
                    }
                }
            }
            if Instant::now() >= ready_deadline {
                break None;
            }
            std::thread::sleep(Duration::from_millis(5));
        };
        let start = Instant::now();
        assert_eq!(
            finish_tool(child, Duration::from_millis(100)),
            Err(Code::Timeout)
        );
        assert!(start.elapsed() < Duration::from_secs(2));
        let pid = pid.expect("fixture child did not become ready");
        assert_eq!(pid, leader);
        assert_eq!(
            unsafe { libc::waitpid(pid, std::ptr::null_mut(), libc::WNOHANG) },
            -1
        );
        assert_eq!(
            std::io::Error::last_os_error().raw_os_error(),
            Some(libc::ECHILD)
        );
    }

    #[test]
    fn c3_cli_timeout_still_includes_child_startup() {
        let home = tempfile::tempdir().unwrap();
        let settings = script(home.path(), "sleep 5; printf late");
        let paths = paths::resolve(home.path(), &settings).unwrap();
        let start = Instant::now();
        assert_eq!(
            run(
                &settings,
                &paths,
                Tool::Integrate(Version::V1),
                Duration::from_millis(100)
            ),
            Err(Code::Timeout)
        );
        assert!(start.elapsed() < Duration::from_secs(2));
    }

    #[test]
    fn c3_cli_timeout_also_bounds_closed_stdout_with_a_running_leader() {
        let home = tempfile::tempdir().unwrap();
        let settings = script(home.path(), "exec 1>&-; sleep 5");
        let paths = paths::resolve(home.path(), &settings).unwrap();
        assert_eq!(
            run(&settings, &paths, Tool::Migrate, Duration::from_millis(100)),
            Err(Code::Timeout)
        );
    }
}
