//! Debug-only manual trial isolation. No WebView command, capability or injected actions.
use crate::{error::Code, settings::Settings};
use std::{
    ffi::CString,
    fs,
    io::{self, Read},
    os::fd::{AsRawFd, FromRawFd},
    os::unix::fs::MetadataExt,
    path::{Path, PathBuf},
};

const IDENTIFIER: &str = "local.modelrouter.gui.c3-runtime";

fn lab() -> PathBuf {
    std::env::var_os("SLUICE_GUI_TRIAL_LAB")
        .map(PathBuf::from)
        .unwrap_or_else(|| {
            let base = std::env::temp_dir();
            fs::canonicalize(&base)
                .unwrap_or(base)
                .join("sluice-gui-trial-lab")
        })
}
const CONFIG: &str = "schema_version = 4\n[server]\ndata_addr = \"127.0.0.1:18917\"\ncontrol_addr = \"127.0.0.1:18918\"\n";

pub fn window_config(
    config: &tauri::utils::config::Config,
) -> Result<&tauri::utils::config::WindowConfig, Code> {
    match config.app.windows.as_slice() {
        [window] if config.identifier == IDENTIFIER && window.label == "main" && !window.create => {
            Ok(window)
        }
        _ => Err(Code::SettingsInvalid),
    }
}

#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Guard {
    root: PathBuf,
    identity: (u64, u64),
}

fn identity(meta: &fs::Metadata) -> (u64, u64) {
    (meta.dev(), meta.ino())
}

fn denied() -> io::Error {
    io::ErrorKind::PermissionDenied.into()
}

fn private_meta(meta: &fs::Metadata, directory: bool) -> bool {
    meta.uid() == unsafe { libc::getuid() }
        && meta.mode() & 0o7077 == 0
        && if directory {
            meta.is_dir()
        } else {
            meta.is_file() && meta.nlink() == 1
        }
}

fn open_at(parent: &fs::File, name: &CString, directory: bool) -> io::Result<fs::File> {
    let flags = libc::O_RDONLY
        | libc::O_NOFOLLOW
        | libc::O_NONBLOCK
        | libc::O_CLOEXEC
        | if directory { libc::O_DIRECTORY } else { 0 };
    let fd = unsafe { libc::openat(parent.as_raw_fd(), name.as_ptr(), flags) };
    if fd < 0 {
        return Err(io::Error::last_os_error());
    }
    Ok(unsafe { fs::File::from_raw_fd(fd) })
}

struct TrialFile {
    file: fs::File,
    parent: fs::File,
    name: CString,
}

impl TrialFile {
    fn validate(&self) -> io::Result<()> {
        let meta = self.file.metadata()?;
        let current = open_at(&self.parent, &self.name, false)?.metadata()?;
        if !private_meta(&meta, false)
            || !private_meta(&current, false)
            || identity(&meta) != identity(&current)
        {
            return Err(denied());
        }
        Ok(())
    }

    fn read(mut self, limit: usize) -> io::Result<Vec<u8>> {
        self.validate()?;
        if self.file.metadata()?.mode() & 0o7777 != 0o600 {
            return Err(denied());
        }
        let mut raw = Vec::new();
        (&mut self.file)
            .take(limit as u64 + 1)
            .read_to_end(&mut raw)?;
        self.validate()?;
        if raw.len() > limit || self.file.metadata()?.mode() & 0o7777 != 0o600 {
            return Err(denied());
        }
        Ok(raw)
    }
}

fn private(path: &Path, root: &Path) -> bool {
    if !path.is_absolute()
        || !path.starts_with(root)
        || !path.to_str().is_some_and(|s| {
            !s.chars().any(char::is_control) && !s.split('/').any(|p| matches!(p, "." | ".."))
        })
    {
        return false;
    }
    for p in path.ancestors() {
        match fs::symlink_metadata(p) {
            Ok(m) if !m.file_type().is_symlink() => {
                if p.starts_with(root)
                    && (m.uid() != unsafe { libc::getuid() }
                        || m.mode() & 0o7077 != 0
                        || !(m.is_dir() || (m.is_file() && m.nlink() == 1)))
                {
                    return false;
                }
            }
            Err(e) if e.kind() == std::io::ErrorKind::NotFound => {}
            _ => return false,
        }
    }
    true
}

impl Guard {
    // Only trial callers use this boundary; normal settings retain their existing semantics.
    fn open(&self, path: &Path) -> io::Result<TrialFile> {
        if !private(path, &self.root) {
            return Err(denied());
        }
        let mut parent = fs::File::open("/")?;
        let mut absolute = PathBuf::from("/");
        let components: Vec<_> = path.components().skip(1).collect();
        for (i, component) in components.iter().enumerate() {
            absolute.push(component.as_os_str());
            let name =
                CString::new(component.as_os_str().as_encoded_bytes()).map_err(|_| denied())?;
            let before = fs::symlink_metadata(&absolute)?;
            let directory = i + 1 != components.len();
            let file = open_at(&parent, &name, directory)?;
            let meta = file.metadata()?;
            if identity(&before) != identity(&meta)
                || absolute.starts_with(&self.root) && !private_meta(&meta, directory)
                || absolute == self.root && identity(&meta) != self.identity
            {
                return Err(denied());
            }
            if !directory {
                let checked = TrialFile { file, parent, name };
                checked.validate()?;
                return Ok(checked);
            }
            parent = file;
        }
        Err(denied())
    }

    pub fn read(&self, path: &Path, limit: usize) -> io::Result<Vec<u8>> {
        let raw = self.open(path)?.read(limit)?;
        if path == self.root.join("core/config.toml") && raw != CONFIG.as_bytes() {
            return Err(denied());
        }
        Ok(raw)
    }

    // The acceptance probe reuses, never substitutes for, this trial guard.
    pub fn acceptance_root(&self) -> Result<&Path, Code> {
        if Self::checked(&self.root, &lab())?.identity != self.identity {
            return Err(Code::SettingsInvalid);
        }
        Ok(&self.root)
    }

    fn checked(root: &Path, lab: &Path) -> Result<Self, Code> {
        let nonce = root
            .file_name()
            .and_then(|s| s.to_str())
            .and_then(|s| s.strip_prefix("c3-runtime.c4_trial_"))
            .ok_or(Code::SettingsInvalid)?;
        if root.parent() != Some(lab)
            || nonce.len() != 32
            || !nonce
                .bytes()
                .all(|c| c.is_ascii_hexdigit() && !c.is_ascii_uppercase())
            || !root.is_dir()
            || !private(root, root)
            || !private(&root.join(".c4-owner"), root)
        {
            return Err(Code::SettingsInvalid);
        }
        let guard = Self {
            root: root.into(),
            identity: identity(&fs::symlink_metadata(root).map_err(|_| Code::SettingsInvalid)?),
        };
        let marker = guard
            .read(&root.join(".c4-owner"), 32)
            .map_err(|_| Code::SettingsInvalid)?;
        if marker != nonce.as_bytes() {
            return Err(Code::SettingsInvalid);
        }
        Ok(guard)
    }

    fn native(
        &self,
        identifier: &str,
        home: &Path,
        config: &Path,
        log: &Path,
        env_home: &Path,
    ) -> bool {
        identifier == IDENTIFIER
            && home == self.root.join("home")
            && home == env_home
            && config == home.join("Library/Application Support").join(IDENTIFIER)
            && log == home.join("Library/Logs").join(IDENTIFIER)
            && [home, config, log].iter().all(|p| private(p, &self.root))
    }

    pub fn settings(&self, value: &Settings) -> Result<(), Code> {
        Self::checked(&self.root, self.root.parent().ok_or(Code::SettingsInvalid)?)?;
        if value.auto_start_core
            || Path::new(&value.router_path) != self.root.join("home/bin/router")
            || value.config_path.as_deref().map(Path::new)
                != Some(self.root.join("core/config.toml").as_path())
            || value.state_dir.as_deref().map(Path::new)
                != Some(self.root.join("core/state").as_path())
            || ![
                Path::new(&value.router_path),
                Path::new(value.config_path.as_deref().unwrap_or("")),
                Path::new(value.state_dir.as_deref().unwrap_or("")),
            ]
            .iter()
            .all(|p| private(p, &self.root))
        {
            return Err(Code::SettingsInvalid);
        }
        self.open(Path::new(&value.router_path))
            .map_err(|_| Code::SettingsInvalid)?;
        let config = self
            .read(&self.root.join("core/config.toml"), 1024)
            .map_err(|_| Code::SettingsInvalid)?;
        if config != CONFIG.as_bytes() {
            return Err(Code::SettingsInvalid);
        }
        for leaf in [
            "router.json",
            "data-token",
            "control-token",
            "session-hmac-key",
            "credential-key",
            "router.db",
            "router.db-wal",
            "router.db-shm",
            "router.db-journal",
        ] {
            let path = self.root.join("core/state").join(leaf);
            match fs::symlink_metadata(&path) {
                Err(e) if e.kind() == io::ErrorKind::NotFound => continue,
                Err(_) => return Err(Code::SettingsInvalid),
                Ok(_) => {}
            }
            match self.open(&path) {
                Ok(file) => {
                    file.validate().map_err(|_| Code::SettingsInvalid)?;
                    if file
                        .file
                        .metadata()
                        .map_err(|_| Code::SettingsInvalid)?
                        .mode()
                        & 0o7777
                        != 0o600
                    {
                        return Err(Code::SettingsInvalid);
                    }
                }
                Err(_) => return Err(Code::SettingsInvalid),
            }
        }
        Ok(())
    }

    pub fn location(&self, home: &Path, settings: &Path) -> Result<(), Code> {
        if home != self.root.join("home")
            || settings
                != home
                    .join("Library/Application Support")
                    .join(IDENTIFIER)
                    .join("gui-settings.json")
            || !private(settings, &self.root)
        {
            return Err(Code::SettingsInvalid);
        }
        Self::checked(&self.root, self.root.parent().ok_or(Code::SettingsInvalid)?)?;
        Ok(())
    }
}

pub fn prepare(
    app: &tauri::App,
    home: &Path,
    config: &Path,
    log: &Path,
) -> Result<Option<Guard>, Code> {
    let Some(root) = std::env::var_os("GUI_C4_TRIAL_ROOT") else {
        return Ok(None);
    };
    let guard = Guard::checked(Path::new(&root), &lab())?;
    let env_home = std::env::var_os("HOME").ok_or(Code::SettingsInvalid)?;
    if !guard.native(
        &app.config().identifier,
        home,
        config,
        log,
        Path::new(&env_home),
    ) || [
        "GUI_G0_PROBE",
        "VITE_GUI_G0_PROBE",
        "GUI_G1_PROBE",
        "VITE_GUI_G1_PROBE",
        "GUI_G2_PROBE",
        "VITE_GUI_G2_PROBE",
        "VITE_GUI_C3_PROBE",
    ]
    .iter()
    .any(|k| std::env::var_os(k).is_some())
        || std::env::var("GUI_C3_PROBE").is_ok_and(|v| v != "paths")
    {
        return Err(Code::SettingsInvalid);
    }
    eprintln!("C4 native isolation verified (manual unless acceptance explicitly opted in)");
    Ok(Some(guard))
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::os::unix::fs::{symlink, DirBuilderExt, PermissionsExt};

    #[test]
    fn trial_window_config_requires_one_deferred_main_before_tauri_build() {
        let mut config: tauri::utils::config::Config =
            serde_json::from_str(include_str!("../tauri.conf.json")).unwrap();
        assert!(window_config(&config).is_err());
        config.identifier = IDENTIFIER.into();
        assert!(window_config(&config).is_err());
        config.app.windows[0].create = false;
        assert_eq!(window_config(&config).unwrap().label, "main");
        config.app.windows[0].label = "other".into();
        assert!(window_config(&config).is_err());
        config.app.windows[0].label = "main".into();
        config.app.windows.push(config.app.windows[0].clone());
        assert!(window_config(&config).is_err());
        config.app.windows.clear();
        assert!(window_config(&config).is_err());
    }

    #[test]
    fn acceptance_status_rejects_external_hardlink_before_matching_bytes() {
        use crate::c4_probe::WorkloadStatus;

        let temp = tempfile::tempdir().unwrap();
        let lab = temp.path().canonicalize().unwrap();
        let root = lab.join(format!("c3-runtime.c4_trial_{}", "d".repeat(32)));
        fs::create_dir(&root).unwrap();
        fs::set_permissions(&root, fs::Permissions::from_mode(0o700)).unwrap();
        let marker = root.join(".c4-owner");
        fs::write(&marker, "d".repeat(32)).unwrap();
        fs::set_permissions(&marker, fs::Permissions::from_mode(0o600)).unwrap();
        let guard = Guard::checked(&root, &lab).unwrap();
        let status = root.join("acceptance.status");
        let outside = lab.join("disposable-external-status");
        fs::write(&outside, "running").unwrap();
        fs::set_permissions(&outside, fs::Permissions::from_mode(0o600)).unwrap();
        fs::hard_link(&outside, &status).unwrap();

        for text in ["running", "failed", "not a status"] {
            fs::write(&outside, text).unwrap();
            assert_eq!(
                WorkloadStatus::Running.matches(&guard, &root),
                Err("io"),
                "multi-link status must be refused before interpreting {text:?}"
            );
            assert_eq!(fs::read_to_string(&outside).unwrap(), text);
        }

        fs::remove_file(&status).unwrap();
        for (text, expected) in [
            ("running", Ok(true)),
            ("paused", Ok(false)),
            ("failed", Err("workload_failed")),
            ("not a status", Ok(false)),
        ] {
            fs::write(&status, text).unwrap();
            fs::set_permissions(&status, fs::Permissions::from_mode(0o600)).unwrap();
            assert_eq!(WorkloadStatus::Running.matches(&guard, &root), expected);
        }
        for (text, stage) in [
            ("paused", WorkloadStatus::Paused),
            ("primed", WorkloadStatus::Primed),
            ("continued", WorkloadStatus::Continued),
            ("running", WorkloadStatus::Running),
        ] {
            fs::write(&status, text).unwrap();
            assert_eq!(stage.matches(&guard, &root), Ok(true));
        }
        fs::write(&status, "x".repeat(32)).unwrap();
        assert_eq!(WorkloadStatus::Running.matches(&guard, &root), Ok(false));
        fs::write(&status, "x".repeat(33)).unwrap();
        assert_eq!(WorkloadStatus::Running.matches(&guard, &root), Err("io"));
        fs::write(&status, [0xff]).unwrap();
        assert_eq!(WorkloadStatus::Running.matches(&guard, &root), Err("io"));
    }

    #[test]
    fn trial_open_file_rechecks_identity_links_and_mode_before_reading() {
        let temp = tempfile::tempdir().unwrap();
        let lab = temp.path().canonicalize().unwrap();
        let root = lab.join(format!("c3-runtime.c4_trial_{}", "c".repeat(32)));
        fs::create_dir(&root).unwrap();
        fs::set_permissions(&root, fs::Permissions::from_mode(0o700)).unwrap();
        let marker = root.join(".c4-owner");
        fs::write(&marker, "c".repeat(32)).unwrap();
        fs::set_permissions(&marker, fs::Permissions::from_mode(0o600)).unwrap();
        let guard = Guard::checked(&root, &lab).unwrap();
        let token = root.join("control-token");
        fs::write(&token, "A".repeat(43)).unwrap();
        fs::set_permissions(&token, fs::Permissions::from_mode(0o600)).unwrap();
        assert_eq!(guard.read(&token, 43).unwrap(), vec![b'A'; 43]);
        let opened = guard.open(&token).unwrap();
        fs::hard_link(&token, lab.join("alias")).unwrap();
        assert!(opened.read(43).is_err(), "opened file became multi-link");
        fs::remove_file(lab.join("alias")).unwrap();
        let opened = guard.open(&token).unwrap();
        fs::set_permissions(&token, fs::Permissions::from_mode(0o644)).unwrap();
        assert!(opened.read(43).is_err(), "opened file became public");
        fs::set_permissions(&token, fs::Permissions::from_mode(0o600)).unwrap();
        let opened = guard.open(&token).unwrap();
        fs::rename(&token, root.join("saved")).unwrap();
        fs::write(&token, "B".repeat(43)).unwrap();
        fs::set_permissions(&token, fs::Permissions::from_mode(0o600)).unwrap();
        assert!(
            opened.read(43).is_err(),
            "entry changed despite safe replacement metadata"
        );
        for leaf in [
            "router.db",
            "router.db-wal",
            "router.db-shm",
            "router.db-journal",
        ] {
            let path = root.join(leaf);
            fs::write(&path, "disposable, not a database").unwrap();
            fs::set_permissions(&path, fs::Permissions::from_mode(0o600)).unwrap();
            let opened = guard.open(&path).unwrap();
            fs::rename(&path, path.with_extension("saved")).unwrap();
            fs::write(&path, "unrelated fixture").unwrap();
            fs::set_permissions(&path, fs::Permissions::from_mode(0o600)).unwrap();
            assert!(opened.read(64).is_err(), "replaced {leaf}");
            assert_eq!(fs::read_to_string(&path).unwrap(), "unrelated fixture");
        }
        fs::rename(&root, lab.join("renamed")).unwrap();
        assert!(guard.read(&token, 43).is_err());
    }

    #[test]
    fn trial_requires_fixed_identifier_owned_marker_and_exact_native_paths() {
        let temp = tempfile::tempdir().unwrap();
        let lab = temp.path().canonicalize().unwrap();
        let root = lab.join(format!("c3-runtime.c4_trial_{}", "a".repeat(32)));
        fs::create_dir(&root).unwrap();
        fs::set_permissions(&root, fs::Permissions::from_mode(0o700)).unwrap();
        let home = root.join("home");
        fs::create_dir(&home).unwrap();
        fs::set_permissions(&home, fs::Permissions::from_mode(0o700)).unwrap();
        let config = home.join("Library/Application Support").join(IDENTIFIER);
        let log = home.join("Library/Logs").join(IDENTIFIER);
        assert!(Guard::checked(&root, &lab).is_err());
        fs::write(root.join(".c4-owner"), "a".repeat(32)).unwrap();
        fs::set_permissions(root.join(".c4-owner"), fs::Permissions::from_mode(0o600)).unwrap();
        let guard = Guard::checked(&root, &lab).unwrap();
        assert!(guard.native(IDENTIFIER, &home, &config, &log, &home));
        assert!(!guard.native("local.modelrouter.gui", &home, &config, &log, &home));
        assert!(!guard.native(IDENTIFIER, &home, &config, &log, temp.path()));
        fs::remove_file(root.join(".c4-owner")).unwrap();
        symlink(temp.path().join("elsewhere"), root.join(".c4-owner")).unwrap();
        assert!(Guard::checked(&root, &lab).is_err());
    }

    #[test]
    fn trial_lightweight_mode_cannot_touch_preferences_outside_its_home() {
        let temp = tempfile::tempdir().unwrap();
        let lab = temp.path().canonicalize().unwrap();
        let nonce = "e".repeat(32);
        let root = lab.join(format!("c3-runtime.c4_trial_{nonce}"));
        fs::create_dir(&root).unwrap();
        fs::set_permissions(&root, fs::Permissions::from_mode(0o700)).unwrap();
        let marker = root.join(".c4-owner");
        fs::write(&marker, nonce).unwrap();
        fs::set_permissions(&marker, fs::Permissions::from_mode(0o600)).unwrap();
        let guard = Guard::checked(&root, &lab).unwrap();

        let home = root.join("home");
        let app = home.join("Library/Application Support").join(IDENTIFIER);
        fs::DirBuilder::new()
            .recursive(true)
            .mode(0o700)
            .create(&app)
            .unwrap();
        assert!(guard
            .location(&home, &app.join("gui-settings.json"))
            .is_ok());
        let outside = lab.join("outside-app");
        fs::create_dir(&outside).unwrap();
        let preference = outside.join("gui-lightweight-mode.json");
        fs::write(&preference, b"true").unwrap();
        fs::set_permissions(&preference, fs::Permissions::from_mode(0o600)).unwrap();
        fs::rename(&app, app.with_extension("saved")).unwrap();
        symlink(&outside, &app).unwrap();
        let store = crate::settings::SettingsStore::new(
            home,
            app,
            std::sync::Arc::new(crate::core::CoreManager::new(root.join("logs"))),
        )
        .with_trial(Some(guard));

        let read = store.lightweight_mode();
        let write = store.set_lightweight_mode(false);
        assert_eq!(fs::read(&preference).unwrap(), b"true");
        assert_eq!(read, Err(Code::SettingsInvalid));
        assert_eq!(write, Err(Code::SettingsInvalid));
    }

    #[test]
    fn trial_settings_reject_changed_paths_auto_start_and_symlinks() {
        let temp = tempfile::tempdir().unwrap();
        let lab = temp.path().canonicalize().unwrap();
        let root = lab.join(format!("c3-runtime.c4_trial_{}", "b".repeat(32)));
        for p in [
            root.clone(),
            root.join("home"),
            root.join("home/bin"),
            root.join("core"),
            root.join("core/state"),
        ] {
            fs::create_dir_all(&p).unwrap();
            fs::set_permissions(p, fs::Permissions::from_mode(0o700)).unwrap();
        }
        for (p, raw) in [
            (root.join(".c4-owner"), "b".repeat(32)),
            (root.join("home/bin/router"), "fake".into()),
            (root.join("core/config.toml"), CONFIG.into()),
        ] {
            fs::write(&p, raw).unwrap();
            fs::set_permissions(p, fs::Permissions::from_mode(0o600)).unwrap();
        }
        let guard = Guard::checked(&root, &lab).unwrap();
        let settings = crate::settings::Settings {
            router_source: crate::settings::RouterSource::Custom,
            router_path: root.join("home/bin/router").to_string_lossy().into(),
            config_path: Some(root.join("core/config.toml").to_string_lossy().into()),
            state_dir: Some(root.join("core/state").to_string_lossy().into()),
            auto_start_core: false,
        };
        assert!(guard.settings(&settings).is_ok());
        let mut bad = settings.clone();
        bad.router_path = "/real/router".into();
        assert!(guard.settings(&bad).is_err());
        bad = settings.clone();
        bad.config_path = None;
        assert!(guard.settings(&bad).is_err());
        bad = settings.clone();
        bad.state_dir = Some("/real/state".into());
        assert!(guard.settings(&bad).is_err());
        bad = settings.clone();
        bad.auto_start_core = true;
        assert!(guard.settings(&bad).is_err());
        let app = root
            .join("home/Library/Application Support")
            .join(IDENTIFIER);
        for p in [
            root.join("home/Library"),
            root.join("home/Library/Application Support"),
            app.clone(),
        ] {
            fs::create_dir(&p).unwrap();
            fs::set_permissions(p, fs::Permissions::from_mode(0o700)).unwrap();
        }
        let store = crate::settings::SettingsStore::new(
            root.join("home"),
            app.clone(),
            std::sync::Arc::new(crate::core::CoreManager::new(root.join("logs"))),
        )
        .with_trial(Some(Guard::checked(&root, &lab).unwrap()));
        store.set(settings.clone()).unwrap();
        assert_eq!(store.get().unwrap(), settings);
        assert_eq!(
            store.set(bad),
            Err(crate::manager::ManagerError::from(Code::SettingsInvalid))
        );
        fs::rename(&app, app.with_extension("saved")).unwrap();
        symlink(app.with_extension("saved"), &app).unwrap();
        assert_eq!(store.get(), Err(Code::SettingsInvalid));
        assert!(matches!(store.inspect(), Err(Code::SettingsInvalid)));
        assert_eq!(
            store.set(settings.clone()),
            Err(crate::manager::ManagerError::from(Code::SettingsInvalid))
        );
        fs::remove_file(&app).unwrap();
        fs::rename(app.with_extension("saved"), &app).unwrap();
        let outside = lab.join("unrelated-token");
        fs::write(&outside, "A".repeat(43)).unwrap();
        fs::set_permissions(&outside, fs::Permissions::from_mode(0o600)).unwrap();
        let paths = store.core_paths().unwrap();
        for leaf in [
            "control-token",
            "data-token",
            "credential-key",
            "router.db",
            "router.db-wal",
            "router.db-shm",
            "router.db-journal",
        ] {
            let entry = root.join("core/state").join(leaf);
            fs::hard_link(&outside, &entry).unwrap();
            assert_eq!(store.get(), Err(Code::SettingsInvalid), "linked {leaf}");
            if leaf == "control-token" {
                assert_eq!(paths.read_token().unwrap_err(), Code::TokenInvalid);
            }
            fs::remove_file(&entry).unwrap();
            symlink(&outside, &entry).unwrap();
            assert_eq!(store.get(), Err(Code::SettingsInvalid), "symlink {leaf}");
            fs::remove_file(entry).unwrap();
        }
        let config_file = root.join("core/config.toml");
        fs::rename(&config_file, root.join("core/saved.toml")).unwrap();
        symlink(root.join("core/saved.toml"), &config_file).unwrap();
        assert_eq!(paths.control_addr(), Err(Code::ConfigUnreadable));
        fs::remove_file(&config_file).unwrap();
        fs::rename(root.join("core/saved.toml"), &config_file).unwrap();
        fs::write(&config_file, CONFIG.replace("18918", "18919")).unwrap();
        assert_eq!(paths.control_addr(), Err(Code::ConfigUnreadable));
        fs::write(&config_file, CONFIG).unwrap();
        fs::rename(root.join("core/state"), root.join("core/saved")).unwrap();
        symlink(root.join("core/saved"), root.join("core/state")).unwrap();
        assert!(guard.settings(&settings).is_err());
    }
}
