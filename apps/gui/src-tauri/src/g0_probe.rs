//! Opt-in debug instrumentation, never compiled into release builds. No Core access.
use std::{thread, time::Duration};
use tauri::Manager;

pub fn enabled() -> bool {
    std::env::var("GUI_G0_PROBE").as_deref() == Ok("1")
}

#[derive(Debug, serde::Deserialize)]
#[serde(rename_all = "camelCase", deny_unknown_fields)]
pub struct FeatureReport {
    context_source: bool,
    int64_preserved: bool,
    is_well_formed: bool,
    rejects_lone_surrogate: bool,
    accepts_surrogate_pair: bool,
}

#[tauri::command]
pub fn g0_probe_report(app: tauri::AppHandle, report: FeatureReport) -> Result<(), &'static str> {
    if !enabled() {
        return Err("probe_disabled");
    }
    eprintln!(
        "G0 WKWebView context.source={} int64={} isWellFormed={} lone={} pair={}",
        report.context_source,
        report.int64_preserved,
        report.is_well_formed,
        report.rejects_lone_surrogate,
        report.accepts_surrogate_pair,
    );
    let window = app.get_webview_window("main").ok_or("window_missing")?;
    eprintln!(
        "G0 window visible={:?} size={:?}",
        window.is_visible(),
        window.inner_size()
    );
    window
        .with_webview(|native| {
            // SAFETY: with_webview runs on the main thread and supplies a live WKWebView.
            let view = unsafe { &*native.inner().cast::<objc2_web_kit::WKWebView>() };
            let policy = unsafe {
                view.configuration()
                    .preferences()
                    .inactiveSchedulingPolicy()
            };
            eprintln!(
                "G0 WKPreferences inactiveSchedulingPolicy={} disabled={}",
                policy.0,
                policy == objc2_web_kit::WKInactiveSchedulingPolicy::None
            );
        })
        .map_err(|_| "native_probe_failed")?;

    thread::spawn(move || {
        thread::sleep(Duration::from_secs(1));
        eprintln!("G0 action=WebviewWindow.close (not a physical red-button click)");
        window.close().expect("probe close failed");
        thread::sleep(Duration::from_secs(1));
        eprintln!("G0 close survived: visible={:?}", window.is_visible());
        window.show().expect("probe show failed");
        window.set_focus().expect("probe focus failed");
        app.run_on_main_thread(move || {
            use objc2::{MainThreadMarker};
            use objc2_app_kit::{NSApplication, NSEvent, NSEventModifierFlags, NSEventType};
            use objc2_foundation::{ns_string, NSPoint};
            let native = NSApplication::sharedApplication(MainThreadMarker::new().unwrap());
            let key = NSEvent::keyEventWithType_location_modifierFlags_timestamp_windowNumber_context_characters_charactersIgnoringModifiers_isARepeat_keyCode(
                NSEventType::KeyDown, NSPoint::new(0.0, 0.0), NSEventModifierFlags::Command,
                0.0, 0, None, ns_string!("q"), ns_string!("q"), false, 12,
            ).expect("probe key event failed");
            let handled = native.mainMenu().expect("probe menu missing").performKeyEquivalent(&key);
            eprintln!("G0 native Cmd+Q key equivalent handled={handled} (synthetic NSEvent)");
        }).expect("probe menu dispatch failed");
        thread::sleep(Duration::from_secs(1));
        app.run_on_main_thread(|| {
            let native = objc2_app_kit::NSApplication::sharedApplication(
                objc2::MainThreadMarker::new().unwrap(),
            );
            eprintln!("G0 action=deferred NSApplication.terminate (NOT an actual Dock Quit click)");
            // Do not re-enter Tao's locked event callback from run_on_main_thread.
            // SAFETY: terminate: is an NSApplication selector accepting a nullable sender.
            unsafe {
                let _: () = objc2::msg_send![&native,
                    performSelector: objc2::sel!(terminate:),
                    withObject: std::ptr::null::<objc2::runtime::AnyObject>(),
                    afterDelay: 0.1_f64
                ];
            }
        })
        .expect("probe terminate dispatch failed");
    });
    Ok(())
}
