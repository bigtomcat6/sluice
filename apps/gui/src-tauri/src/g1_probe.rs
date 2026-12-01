//! Explicit debug-only WKWebView integration harness; never part of release.
use std::path::Path;
use tauri::Manager;

fn allowed(identifier: &str, mode: &str, g0: bool) -> bool {
    identifier == "local.modelrouter.gui.g1-runtime"
        && matches!(mode, "paths" | "owned" | "external" | "quit" | "native")
        && !g0
}

pub fn mode(app: &tauri::AppHandle) -> Option<String> {
    let mode = std::env::var("GUI_G1_PROBE").ok()?;
    allowed(&app.config().identifier, &mode, crate::g0_probe::enabled()).then_some(mode)
}

pub fn prepare(app: &tauri::App, home: &Path, config: &Path, log: &Path) {
    if std::env::var_os("GUI_G1_PROBE").is_none() {
        return;
    }
    let mode = mode(app.handle()).expect("G1 probe requires isolated identifier and G0 disabled");
    eprintln!(
        "G1 native home={} config={} log={}",
        home.display(),
        config.display(),
        log.display()
    );
    if mode == "paths" {
        // Before SettingsStore/ControlClient and before the WebView can mount.
        std::process::exit(0);
    }
    assert!(config.ends_with("local.modelrouter.gui.g1-runtime"));
    assert!(log.ends_with("local.modelrouter.gui.g1-runtime"));
}

pub fn guard_settings(settings: &crate::settings::Settings) {
    let router = Path::new(&settings.router_path);
    let base = router.parent().expect("G1 lab router missing");
    assert_eq!(
        base.file_name().and_then(|s| s.to_str()),
        Some("router-lab")
    );
    assert_eq!(
        router.file_name().and_then(|s| s.to_str()),
        Some("lab-router")
    );
    assert_eq!(
        settings.config_path.as_deref().map(Path::new),
        Some(base.join("core/config.toml").as_path())
    );
    assert_eq!(
        settings.state_dir.as_deref().map(Path::new),
        Some(base.join("core/state").as_path())
    );
    assert_eq!(
        crate::paths::control_addr(&base.join("core/config.toml")).as_deref(),
        Ok("127.0.0.1:18788")
    );
}

#[derive(Debug, serde::Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum Step {
    NativeView,
    Ready,
    EventAcl,
    InitialGoA,
    InitialGoB,
    BaselineGoA,
    WaitingCli,
    CliGoB,
    UiGoA,
    Navigation,
    Settings,
    Logs,
    QuitCancel,
    Stop,
    Stopped,
    Complete,
    External,
    QuitWait,
    NativeQuit,
}

#[derive(serde::Deserialize)]
#[serde(tag = "kind", rename_all = "snake_case", deny_unknown_fields)]
pub enum Action {
    Report { step: Step, ok: bool },
    MenuQuit,
    CloseReopen,
    NativeQuit,
}

#[tauri::command]
pub fn g1_probe(app: tauri::AppHandle, action: Action) -> Result<(), &'static str> {
    mode(&app)
        .filter(|m| m != "paths")
        .ok_or("probe_disabled")?;
    match action {
        Action::Report { step, ok } => {
            let at = std::time::SystemTime::now()
                .duration_since(std::time::UNIX_EPOCH)
                .map_err(|_| "io")?
                .as_millis();
            eprintln!("G1 step={step:?} ok={ok} at_ms={at}");
        }
        Action::MenuQuit => {
            app.run_on_main_thread(|| {
                use objc2_app_kit::{NSApplication, NSEvent, NSEventModifierFlags, NSEventType};
                use objc2_foundation::{ns_string, NSPoint};
                let native = NSApplication::sharedApplication(objc2::MainThreadMarker::new().unwrap());
                let key = NSEvent::keyEventWithType_location_modifierFlags_timestamp_windowNumber_context_characters_charactersIgnoringModifiers_isARepeat_keyCode(
                    NSEventType::KeyDown, NSPoint::new(0.0, 0.0), NSEventModifierFlags::Command,
                    0.0, 0, None, ns_string!("q"), ns_string!("q"), false, 12,
                ).unwrap();
                let handled = native.mainMenu().unwrap().performKeyEquivalent(&key);
                eprintln!("G1 synthetic Cmd+Q handled={handled}");
            }).map_err(|_| "io")?;
        }
        Action::CloseReopen => {
            let window = app.get_webview_window("main").ok_or("window_missing")?;
            std::thread::spawn(move || {
                let closed = window.close().is_ok();
                std::thread::sleep(std::time::Duration::from_millis(500));
                eprintln!(
                    "G1 API close hidden={}",
                    closed && matches!(window.is_visible(), Ok(false))
                );
                // Do not re-enter Tao's locked callback via its AppKit delegate.
                let _ = window.show().and_then(|_| window.set_focus());
                std::thread::sleep(std::time::Duration::from_millis(500));
                eprintln!(
                    "G1 API show visible={} (not Dock reopen)",
                    matches!(window.is_visible(), Ok(true))
                );
            });
        }
        Action::NativeQuit => {
            app.run_on_main_thread(|| {
                let native = objc2_app_kit::NSApplication::sharedApplication(objc2::MainThreadMarker::new().unwrap());
                eprintln!("G1 deferred native terminate (not Dock click)");
                // SAFETY: schedule terminate on the run loop, outside Tao's locked callback.
                unsafe {
                    let _: () = objc2::msg_send![&native, performSelector: objc2::sel!(terminate:),
                        withObject: std::ptr::null::<objc2::runtime::AnyObject>(), afterDelay: 0.1_f64];
                }
            }).map_err(|_| "io")?;
        }
    }
    Ok(())
}

pub fn inject(webview: &tauri::WebviewWindow) {
    if let Some(mode) = mode(webview.app_handle()).filter(|m| m != "paths") {
        let _ = webview.with_webview(|native| {
            // SAFETY: live WKWebView supplied on the main thread.
            let _view = unsafe { &*native.inner().cast::<objc2_web_kit::WKWebView>() };
            eprintln!("G1 native WKWebView attached=true");
        });
        let script = format!("({})({mode:?})", include_str!("../../src/dev/g1-probe.js"));
        if webview.eval(script).is_err() {
            eprintln!("G1 inject failed");
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn probe_requires_isolated_identifier_known_mode_and_no_g0() {
        for mode in ["paths", "owned", "external", "quit", "native"] {
            assert!(allowed("local.modelrouter.gui.g1-runtime", mode, false));
            assert!(!allowed("local.modelrouter.gui", mode, false));
            assert!(!allowed("local.modelrouter.gui.g1-runtime", mode, true));
        }
        for mode in ["", "1", "arbitrary-command"] {
            assert!(!allowed("local.modelrouter.gui.g1-runtime", mode, false));
        }
    }

    #[test]
    fn probe_reports_cannot_carry_free_text_paths_or_bodies() {
        assert!(
            serde_json::from_str::<Action>(r#"{"kind":"report","step":"ready","ok":true}"#).is_ok()
        );
        for raw in [
            r#"{"kind":"report","step":"ready","ok":true,"body":"secret"}"#,
            r#"{"kind":"report","step":"secret","ok":true}"#,
            r#"{"kind":"exec","path":"/bin/sh"}"#,
        ] {
            assert!(serde_json::from_str::<Action>(raw).is_err());
        }
    }
}
