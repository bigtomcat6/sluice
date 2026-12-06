//! Opt-in C3 validation only; this module and its script are excluded from release.
use std::{
    fs,
    io::Read,
    os::unix::fs::MetadataExt,
    path::{Path, PathBuf},
    sync::Arc,
};
use tauri::Manager;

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

fn allowed(identifier: &str, mode: &str, other: bool) -> bool {
    identifier == IDENTIFIER && matches!(mode, "paths" | "workflow" | "migration") && !other
}

fn sandbox(home: &Path, lab: &Path, mode: &str) -> Option<PathBuf> {
    if !clean_absolute(home) || home.file_name()? != "home" {
        return None;
    }
    let base = home.parent()?;
    if base.parent()? != lab {
        return None;
    }
    let name = base.file_name()?.to_str()?;
    let suffix = match mode {
        "workflow" => name.strip_prefix("c3-runtime."),
        "migration" => name.strip_prefix("c3-migration."),
        "paths" => name
            .strip_prefix("c3-runtime.")
            .or_else(|| name.strip_prefix("c3-migration.")),
        _ => None,
    }?;
    (!suffix.is_empty()
        && suffix.len() <= 64
        && suffix
            .bytes()
            .all(|b| b.is_ascii_alphanumeric() || b"_-".contains(&b)))
    .then(|| base.to_path_buf())
}

fn settings_match(value: &crate::settings::Settings, base: &Path) -> bool {
    !value.auto_start_core
        && clean_absolute(Path::new(&value.router_path))
        && Path::new(&value.router_path) == base.join("home/bin/router")
        && value.config_path.as_deref().map(Path::new)
            == Some(base.join("core/config.toml").as_path())
        && value.state_dir.as_deref().map(Path::new) == Some(base.join("core/state").as_path())
        && value
            .config_path
            .as_deref()
            .is_some_and(|p| clean_absolute(Path::new(p)))
        && value
            .state_dir
            .as_deref()
            .is_some_and(|p| clean_absolute(Path::new(p)))
}

fn clean_absolute(path: &Path) -> bool {
    path.is_absolute()
        && path.to_str().is_some_and(|s| {
            !s.chars().any(char::is_control) && !s.split('/').any(|part| matches!(part, "." | ".."))
        })
}

// Inspect metadata only, never follow a symlink or open state/auth/token/DB files.
fn private_tree(path: &Path, base: &Path) -> bool {
    if !clean_absolute(path) || !path.starts_with(base) || !base.is_dir() {
        return false;
    }
    for ancestor in path.ancestors() {
        match fs::symlink_metadata(ancestor) {
            Ok(meta) => {
                if meta.file_type().is_symlink() {
                    return false;
                }
                if ancestor.starts_with(base)
                    && (meta.uid() != unsafe { libc::getuid() }
                        || meta.mode() & 0o077 != 0
                        || meta.mode() & 0o7000 != 0
                        || !(meta.is_dir() || meta.is_file()))
                {
                    return false;
                }
            }
            Err(e) if e.kind() == std::io::ErrorKind::NotFound => {}
            Err(_) => return false,
        }
    }
    true
}

pub fn mode(app: &tauri::AppHandle) -> Option<String> {
    let mode = std::env::var("GUI_C3_PROBE").ok()?;
    let other = [
        "GUI_G0_PROBE",
        "VITE_GUI_G0_PROBE",
        "GUI_G1_PROBE",
        "VITE_GUI_G1_PROBE",
        "GUI_G2_PROBE",
        "VITE_GUI_G2_PROBE",
    ]
    .iter()
    .any(|key| std::env::var_os(key).is_some());
    allowed(&app.config().identifier, &mode, other).then_some(mode)
}

fn native_paths(home: &Path, config: &Path, log: &Path, env_home: &Path, mode: &str) -> bool {
    let lab = lab();
    let Some(base) = sandbox(home, &lab, mode) else {
        return false;
    };
    home == env_home
        && config == home.join("Library/Application Support").join(IDENTIFIER)
        && log == home.join("Library/Logs").join(IDENTIFIER)
        && [home, config, log]
            .iter()
            .all(|path| private_tree(path, &base))
}

pub fn prepare(
    app: &tauri::App,
    home: &Path,
    config: &Path,
    log: &Path,
) -> Result<(), &'static str> {
    if std::env::var_os("GUI_C3_PROBE").is_none() {
        return Ok(());
    }
    let mode = mode(app.handle()).ok_or("c3_probe_invalid")?;
    eprintln!(
        "C3 native home={} config={} log={}",
        home.display(),
        config.display(),
        log.display()
    );
    let env_home = std::env::var_os("HOME").ok_or("c3_probe_invalid")?;
    if !native_paths(home, config, log, Path::new(&env_home), &mode) {
        return Err("c3_probe_invalid");
    }
    if mode == "paths" {
        // No SettingsStore, ControlClient or App mount, including on a fresh HOME.
        std::process::exit(0);
    }
    let settings = config.join("gui-settings.json");
    let lab = lab();
    if !private_tree(
        &settings,
        &sandbox(home, &lab, &mode).ok_or("c3_probe_invalid")?,
    ) || !settings.is_file()
    {
        return Err("c3_probe_invalid");
    }
    Ok(())
}

fn config_safe(tree: &toml::Value, mode: &str) -> bool {
    let Some(table) = tree.as_table() else {
        return false;
    };
    let schema = tree.get("schema_version").and_then(toml::Value::as_integer);
    let legacy = mode == "migration" && schema == Some(3);
    (schema == Some(4) || legacy)
        && table.keys().all(|k| {
            matches!(k.as_str(), "schema_version" | "server") || (legacy && k == "endpoints")
        })
        && tree
            .get("server")
            .and_then(toml::Value::as_table)
            .is_some_and(|s| {
                s.len() == 2
                    && s.get("data_addr").and_then(toml::Value::as_str) == Some("127.0.0.1:18917")
                    && s.get("control_addr").and_then(toml::Value::as_str)
                        == Some("127.0.0.1:18918")
            })
}

pub fn guard_settings(
    value: &crate::settings::Settings,
    home: &Path,
    mode: &str,
) -> Result<(), &'static str> {
    let invalid = || "c3_probe_invalid";
    let lab = lab();
    let base = sandbox(home, &lab, mode).ok_or_else(invalid)?;
    if !settings_match(value, &base) {
        return Err(invalid());
    }
    let config = base.join("core/config.toml");
    for path in [
        base.join("home/bin/router"),
        config.clone(),
        base.join("core/state"),
    ] {
        if !private_tree(&path, &base) {
            return Err(invalid());
        }
    }
    let mut raw = String::new();
    crate::paths::open_private(&config)
        .map_err(|_| invalid())?
        .take(65537)
        .read_to_string(&mut raw)
        .map_err(|_| invalid())?;
    if raw.len() > 65536 {
        return Err(invalid());
    }
    let tree = toml::from_str(&raw).map_err(|_| invalid())?;
    if !config_safe(&tree, mode) {
        return Err(invalid());
    }
    Ok(())
}

#[derive(Debug, serde::Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum Checkpoint {
    NativeView,
    Ready,
    CoreStarted,
    BigFormOpened,
    BigEditorClosed,
    BigCardVisible,
    BigCardReady,
    SmallFormWaiting,
    SmallFormOpened,
    ModelsSaved,
    ProvidersSaved,
    BuildSaved,
    GrayProvider,
    BigReady,
    BigRow,
    SmallReady,
    SmallRow,
    TesterSaved,
    BuildEdited,
    Step5Done,
    Fragment,
    KeyAbsent,
    StopConfirm,
    Stopped,
    ProbeComplete,
    Failed,
}

#[derive(serde::Deserialize)]
#[serde(tag = "kind", rename_all = "snake_case", deny_unknown_fields)]
pub enum Action {
    Report { step: Checkpoint, ok: bool },
    // A struct variant also rejects extra fields (serde unit variants do not).
    Quit {},
}

fn report(step: Checkpoint, ok: bool) -> Result<(), &'static str> {
    let at = std::time::SystemTime::now()
        .duration_since(std::time::UNIX_EPOCH)
        .map_err(|_| "io")?
        .as_millis();
    eprintln!("C3 step={step:?} ok={ok} at_ms={at}");
    Ok(())
}

#[tauri::command]
pub fn c3_probe(app: tauri::AppHandle, action: Action) -> Result<(), &'static str> {
    mode(&app)
        .filter(|m| m != "paths")
        .ok_or("probe_disabled")?;
    match action {
        Action::Report { step, ok } => report(step, ok)?,
        Action::Quit {} => {
            let state = app
                .state::<Arc<crate::core::CoreManager>>()
                .state()
                .map_err(|_| "io")?;
            if !matches!(state.kind.as_str(), "none" | "exited") {
                return Err("core_owned");
            }
            // Preserve normal quit/ExitRequested/Exit cleanup; never process::exit here.
            crate::core::request_exit(&app);
        }
    }
    Ok(())
}

pub fn inject(window: &tauri::WebviewWindow) {
    if let Some(mode) = mode(window.app_handle()).filter(|m| m != "paths") {
        if window
            .with_webview(|native| {
                // SAFETY: the main thread receives the live WKWebView from Tauri.
                let _view = unsafe { &*native.inner().cast::<objc2_web_kit::WKWebView>() };
                let _ = report(Checkpoint::NativeView, true);
            })
            .is_err()
        {
            let _ = report(Checkpoint::Failed, false);
            return;
        }
        if window
            .eval(format!(
                "({})({mode:?})",
                include_str!("../../src/dev/c3-probe.js")
            ))
            .is_err()
        {
            let _ = report(Checkpoint::Failed, false);
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::{fs, os::unix::fs::PermissionsExt};

    #[test]
    fn gate_is_exact_and_exclusive() {
        for mode in ["paths", "workflow", "migration"] {
            assert!(allowed(IDENTIFIER, mode, false));
            assert!(!allowed(IDENTIFIER, mode, true));
            for id in [
                "local.modelrouter.gui",
                "local.modelrouter.gui.g1-runtime",
                "local.modelrouter.gui.c3-runtime.extra",
            ] {
                assert!(!allowed(id, mode, false));
            }
        }
        for mode in ["", "owned", "exec", "workflow ", "https://example.com"] {
            assert!(!allowed(IDENTIFIER, mode, false));
        }
    }

    #[test]
    fn actions_are_fixed_and_have_no_payload_escape_hatch() {
        for raw in [
            r#"{"kind":"report","step":"big_ready","ok":true}"#,
            r#"{"kind":"report","step":"big_form_opened","ok":true}"#,
            r#"{"kind":"report","step":"big_editor_closed","ok":true}"#,
            r#"{"kind":"report","step":"big_card_visible","ok":true}"#,
            r#"{"kind":"report","step":"big_card_ready","ok":true}"#,
            r#"{"kind":"report","step":"small_form_waiting","ok":true}"#,
            r#"{"kind":"report","step":"small_form_opened","ok":true}"#,
            r#"{"kind":"quit"}"#,
        ] {
            assert!(serde_json::from_str::<Action>(raw).is_ok());
        }
        for raw in [
            r#"{"kind":"report","step":"big_ready","ok":true,"body":"secret"}"#,
            r#"{"kind":"report","step":"big_card_visible","ok":true,"body":"secret"}"#,
            r#"{"kind":"report","step":"small_form_waiting","ok":true,"selector":"input"}"#,
            r#"{"kind":"report","step":"/private/path","ok":true}"#,
            r#"{"kind":"report","step":"ready","ok":"true"}"#,
            r#"{"kind":"report","step":"ready","ok":true,"timestamp":"anything"}"#,
            r#"{"kind":"quit","path":"/bin/sh"}"#,
            r#"{"kind":"eval","script":"alert(1)"}"#,
            r#"{"kind":"exec","args":[]}"#,
        ] {
            assert!(serde_json::from_str::<Action>(raw).is_err());
        }
    }

    #[test]
    fn home_requires_new_named_sandbox_not_default_lab() {
        let lab = lab();
        let lab = lab.as_path();
        for (name, mode) in [
            ("c3-runtime.A1", "workflow"),
            ("c3-migration.B2", "migration"),
        ] {
            let base = lab.join(name);
            assert_eq!(sandbox(&base.join("home"), lab, mode), Some(base.clone()));
            assert_eq!(sandbox(&base.join("home"), lab, "paths"), Some(base));
        }
        for home in [
            lab.join("core/home"),
            lab.join("c3-runtime./home"),
            lab.join("c3-runtime.x/../home"),
            PathBuf::from("relative/home"),
            lab.join("c3-runtime.x/home/nested"),
        ] {
            assert!(sandbox(&home, lab, "workflow").is_none());
        }
        assert!(sandbox(&lab.join("c3-migration.x/home"), lab, "workflow").is_none());
        assert!(sandbox(&lab.join("c3-runtime.x/home"), lab, "migration").is_none());
    }

    fn value(base: &Path) -> crate::settings::Settings {
        crate::settings::Settings {
            router_source: crate::settings::RouterSource::Custom,
            router_path: base.join("home/bin/router").to_str().unwrap().into(),
            config_path: Some(base.join("core/config.toml").to_str().unwrap().into()),
            state_dir: Some(base.join("core/state").to_str().unwrap().into()),
            auto_start_core: false,
        }
    }

    #[test]
    fn all_three_explicit_paths_share_sandbox_and_never_autostart() {
        let base = Path::new("/approved/router-lab/c3-runtime.x");
        let good = value(base);
        assert!(settings_match(&good, base));
        let mut bad = good.clone();
        bad.auto_start_core = true;
        assert!(!settings_match(&bad, base));
        let mut bad = good.clone();
        bad.config_path = None;
        assert!(!settings_match(&bad, base));
        let mut bad = good.clone();
        bad.state_dir = None;
        assert!(!settings_match(&bad, base));
        let mut bad = good.clone();
        bad.router_path = "/usr/local/bin/router".into();
        assert!(!settings_match(&bad, base));
        let mut bad = good.clone();
        bad.state_dir = Some("/approved/router-lab/core/state".into());
        assert!(!settings_match(&bad, base));
        let mut bad = good;
        bad.config_path = Some("/approved/router-lab/c3-runtime.other/core/config.toml".into());
        assert!(!settings_match(&bad, base));
    }

    #[test]
    fn existing_paths_must_be_private_owned_and_not_symlinks() {
        let tmp = tempfile::tempdir().unwrap();
        let base = tmp.path().canonicalize().unwrap();
        fs::set_permissions(&base, fs::Permissions::from_mode(0o700)).unwrap();
        assert!(private_tree(&base.join("missing/file"), &base));
        fs::create_dir(base.join("core")).unwrap();
        fs::set_permissions(base.join("core"), fs::Permissions::from_mode(0o700)).unwrap();
        fs::write(base.join("core/config.toml"), "synthetic").unwrap();
        fs::set_permissions(
            base.join("core/config.toml"),
            fs::Permissions::from_mode(0o600),
        )
        .unwrap();
        assert!(private_tree(&base.join("core/config.toml"), &base));
        fs::set_permissions(base.join("core"), fs::Permissions::from_mode(0o755)).unwrap();
        assert!(!private_tree(&base.join("core/config.toml"), &base));
        fs::set_permissions(base.join("core"), fs::Permissions::from_mode(0o700)).unwrap();
        std::os::unix::fs::symlink(base.join("core"), base.join("alias")).unwrap();
        assert!(!private_tree(&base.join("alias/config.toml"), &base));
        assert!(!private_tree(&base.join("core/../missing"), &base));
        assert!(!private_tree(Path::new("/elsewhere"), &base));
    }

    #[test]
    fn config_guard_has_fixed_loopback_ports_and_no_auth_file_override() {
        let raw = "schema_version=4\n[server]\ndata_addr='127.0.0.1:18917'\ncontrol_addr='127.0.0.1:18918'\n";
        assert!(config_safe(&toml::from_str(raw).unwrap(), "workflow"));
        for bad in [
            raw.replace("18918", "18788"),
            raw.replace("127.0.0.1", "0.0.0.0"),
            format!("opencode_auth_file='/real/auth.json'\n{raw}"),
            raw.replace("schema_version=4", "schema_version=3"),
        ] {
            assert!(!config_safe(&toml::from_str(&bad).unwrap(), "workflow"));
        }
        assert!(config_safe(
            &toml::from_str(&raw.replace("schema_version=4", "schema_version=3")).unwrap(),
            "migration"
        ));
    }
}
