//! Opt-in, isolated debug-only native G2 acceptance probe.
use objc2::ClassType;
use std::{
    path::Path,
    sync::atomic::{AtomicBool, AtomicU8, Ordering},
};
use tauri::Manager;

static ACTIVE: AtomicBool = AtomicBool::new(false);
static TITLE: AtomicU8 = AtomicU8::new(0);

fn allowed(identifier: &str, mode: &str, other_probe: bool) -> bool {
    identifier == "local.modelrouter.gui.g2-runtime"
        && matches!(mode, "paths" | "owned" | "auto" | "external" | "quit")
        && !other_probe
}

pub fn mode(app: &tauri::AppHandle) -> Option<String> {
    let mode = std::env::var("GUI_G2_PROBE").ok()?;
    let other = ["GUI_G0_PROBE", "VITE_GUI_G0_PROBE", "GUI_G1_PROBE"]
        .iter()
        .any(|key| std::env::var_os(key).is_some());
    allowed(&app.config().identifier, &mode, other).then_some(mode)
}

pub fn prepare(app: &tauri::App, home: &Path, config: &Path, log: &Path) {
    if std::env::var_os("GUI_G2_PROBE").is_none() {
        return;
    }
    let mode = mode(app.handle()).expect("G2 requires isolated identifier and other probes unset");
    eprintln!(
        "G2 native home={} config={} log={}",
        home.display(),
        config.display(),
        log.display()
    );
    if mode == "paths" {
        std::process::exit(0);
    }
    assert_eq!(
        home,
        Path::new(&std::env::var("HOME").expect("isolated HOME"))
    );
    assert!(config.starts_with(home) && config.ends_with("local.modelrouter.gui.g2-runtime"));
    assert!(log.starts_with(home) && log.ends_with("local.modelrouter.gui.g2-runtime"));
    ACTIVE.store(true, Ordering::SeqCst);
}

#[derive(Debug, serde::Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum Step {
    Ready,
    InitialGoA,
    InitialGoB,
    Baseline,
    MenuStart,
    MenuBeforeConfirm,
    MenuCancel,
    MenuConfirmed,
    Hidden,
    CliObserved,
    Restored,
    StopConfirm,
    Stopped,
    External,
    QuitConfirm,
    Complete,
    NativeGoA,
    NativeGoB,
    NativeOther,
    SnapshotSend,
    EventsSend,
    SelectSend,
    SelectOk,
    ConnectFailed,
    CoreStart,
    ActionFocused,
    NativeFlip,
    FlipRestored,
}

pub fn report(step: Step, ok: bool) {
    if ACTIVE.load(Ordering::SeqCst) {
        let at = std::time::SystemTime::now()
            .duration_since(std::time::UNIX_EPOCH)
            .unwrap()
            .as_millis();
        eprintln!("G2 step={step:?} ok={ok} at_ms={at}");
    }
}

#[derive(serde::Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum Item {
    GoA,
    GoB,
    Start,
    Stop,
    #[serde(skip)]
    Restart,
    Quit,
}
impl Item {
    fn text(&self) -> &'static str {
        match self {
            Self::GoA => "go-a",
            Self::GoB => "go-b",
            Self::Start => "启动 Core",
            Self::Stop => "停止 Core…",
            Self::Restart => "重启 Core",
            Self::Quit => "退出 Sluice",
        }
    }
}

#[derive(serde::Deserialize)]
#[serde(tag = "kind", rename_all = "snake_case", deny_unknown_fields)]
pub enum Action {
    Report { step: Step, ok: bool },
    Read,
    Click { item: Item },
    Hide,
}

#[derive(Default, serde::Serialize)]
pub struct View {
    title_a: bool,
    title_b: bool,
    icon: bool,
    a_checked: bool,
    b_checked: bool,
    start_enabled: bool,
    stop_enabled: bool,
    visible: bool,
    focused: bool,
}

// Only fixed lab/menu labels are inspected. No arbitrary selector, URL, path or command.
unsafe fn find(
    menu: *mut objc2::runtime::AnyObject,
    text: &str,
) -> Option<(*mut objc2::runtime::AnyObject, isize)> {
    let count: isize = objc2::msg_send![menu, numberOfItems];
    for index in 0..count {
        let item: *mut objc2::runtime::AnyObject = objc2::msg_send![menu, itemAtIndex: index];
        let title: objc2::rc::Retained<objc2_foundation::NSString> = objc2::msg_send![item, title];
        if title.to_string() == text {
            return Some((menu, index));
        }
        let sub: *mut objc2::runtime::AnyObject = objc2::msg_send![item, submenu];
        if !sub.is_null() {
            if let Some(found) = find(sub, text) {
                return Some(found);
            }
        }
    }
    None
}

thread_local! {
    static OPEN_MENU: std::cell::RefCell<Option<objc2::rc::Retained<objc2::runtime::AnyObject>>> = const { std::cell::RefCell::new(None) };
}

objc2::define_class!(
    #[unsafe(super(objc2_foundation::NSObject))]
    #[name = "SluiceG2MenuCapture"]
    struct MenuCapture;

    impl MenuCapture {
        #[unsafe(method(opened:))]
        fn opened(&self, note: &objc2::runtime::AnyObject) {
            // SAFETY: AppKit's documented tracking notification supplies the live NSMenu.
            unsafe {
                let menu: *mut objc2::runtime::AnyObject = objc2::msg_send![note, object];
                OPEN_MENU.with(|slot| *slot.borrow_mut() = objc2::rc::Retained::retain(menu));
                let mode = objc2_foundation::NSString::from_str("NSEventTrackingRunLoopMode");
                let modes: objc2::rc::Retained<objc2::runtime::AnyObject> = objc2::msg_send![objc2::runtime::AnyClass::get(c"NSArray").unwrap(), arrayWithObject: &*mode];
                let _: () = objc2::msg_send![self, performSelector: objc2::sel!(close:), withObject: menu, afterDelay: 0.01_f64, inModes: &*modes];
            }
        }

        #[unsafe(method(close:))]
        fn close(&self, menu: &objc2::runtime::AnyObject) {
            // SAFETY: Foundation retains the selector argument until this tracking-loop callback.
            unsafe { let _: () = objc2::msg_send![menu, cancelTracking]; }
        }
    }
);

fn native(app: &tauri::AppHandle, click: Option<Item>) -> Result<View, &'static str> {
    let c8 = std::env::var("GUI_C4_ACCEPTANCE").as_deref() == Ok("c8");
    let tray = app.tray_by_id("sluice").ok_or("tray_missing")?;
    let mut view = tray
        .with_inner_tray_icon(move |inner| {
            let status = inner.ns_status_item().ok_or("tray_missing")?;
            // SAFETY: public getter supplies the live NSStatusItem on the main thread.
            unsafe {
                let button: *mut objc2::runtime::AnyObject = objc2::msg_send![&status, button];
                if button.is_null() {
                    return Err("tray_missing");
                }
                let title: objc2::rc::Retained<objc2_foundation::NSString> =
                    objc2::msg_send![button, title];
                let image: *mut objc2::runtime::AnyObject = objc2::msg_send![button, image];
                let view = View {
                    title_a: title.to_string() == "go-a",
                    title_b: title.to_string() == "go-b",
                    icon: !image.is_null(),
                    ..View::default()
                };
                if let Some(item) = click {
                    use objc2::runtime::AnyClass;
                    use objc2_foundation::NSObject;
                    OPEN_MENU.with(|slot| *slot.borrow_mut() = None);
                    let observer: objc2::rc::Retained<MenuCapture> = objc2::msg_send![MenuCapture::class(), new];
                    let center_class = AnyClass::get(c"NSNotificationCenter").unwrap();
                    let center: *mut objc2::runtime::AnyObject = objc2::msg_send![center_class, defaultCenter];
                    let name = objc2_foundation::NSString::from_str("NSMenuDidBeginTrackingNotification");
                    let _: () = objc2::msg_send![center, addObserver: &*observer, selector: objc2::sel!(opened:), name: &*name, object: std::ptr::null::<NSObject>()];
                    // A native tray-view mouse event avoids show_menu's RefCell borrow across
                    // its nested AppKit loop (normal snapshot publishing may re-enter it).
                    let views: *mut objc2::runtime::AnyObject = objc2::msg_send![button, subviews];
                    let count: usize = objc2::msg_send![views, count];
                    let class = AnyClass::get(c"TaoTrayTarget").ok_or("tray_missing")?;
                    let mut target = std::ptr::null_mut::<objc2::runtime::AnyObject>();
                    for index in 0..count {
                        let view: *mut objc2::runtime::AnyObject = objc2::msg_send![views, objectAtIndex: index];
                        let matches: bool = objc2::msg_send![view, isKindOfClass: class];
                        if matches { target = view; break; }
                    }
                    if target.is_null() { return Err("tray_missing"); }
                    let window: *mut objc2::runtime::AnyObject = objc2::msg_send![button, window];
                    let number: isize = objc2::msg_send![window, windowNumber];
                    use objc2_app_kit::{NSEvent, NSEventType, NSEventModifierFlags};
                    let event = NSEvent::mouseEventWithType_location_modifierFlags_timestamp_windowNumber_context_eventNumber_clickCount_pressure(
                        NSEventType::LeftMouseDown, objc2_foundation::NSPoint::new(1.0, 1.0),
                        NSEventModifierFlags::empty(), 0.0, number, None, 0, 1, 1.0).ok_or("io")?;
                    if c8 { eprintln!("C8 helper=menu edge=TrackingEnter"); }
                    let _: () = objc2::msg_send![target, mouseDown: &*event];
                    if c8 { eprintln!("C8 helper=menu edge=TrackingReturn"); }
                    let _: () = objc2::msg_send![center, removeObserver: &*observer];
                    let menu = OPEN_MENU.with(|slot| slot.borrow_mut().take()).ok_or("menu_missing")?;
                    let (parent, index) = find(objc2::rc::Retained::as_ptr(&menu).cast_mut(), item.text()).ok_or("item_missing")?;
                    let row: *mut objc2::runtime::AnyObject =
                        objc2::msg_send![parent, itemAtIndex: index];
                    let enabled: bool = objc2::msg_send![row, isEnabled];
                    if !enabled {
                        return Err("item_disabled");
                    }
                    // AppKit invokes the installed muda NSMenuItem target/action, including auto-flip.
                    if c8 { eprintln!("C8 helper=menu edge=ActionEnter"); }
                    let _: () = objc2::msg_send![parent, performActionForItemAtIndex: index];
                    if c8 { eprintln!("C8 helper=menu edge=ActionReturn"); }
                }
                Ok(view)
            }
        })
        .map_err(|_| "io")??;
    let window = app.get_webview_window("main").ok_or("window_missing")?;
    if c8 {
        eprintln!("C8 helper=menu edge=ChecksEnter");
    }
    (
        view.a_checked,
        view.b_checked,
        view.start_enabled,
        view.stop_enabled,
    ) = crate::tray::probe_checks(app)?;
    view.visible = window.is_visible().map_err(|_| "io")?;
    view.focused = window.is_focused().map_err(|_| "io")?;
    if c8 {
        eprintln!("C8 helper=menu edge=ChecksReturn");
    }
    Ok(view)
}

pub fn observe_title(app: &tauri::AppHandle) {
    if !ACTIVE.load(Ordering::SeqCst) {
        return;
    }
    if let Ok(view) = native(app, None) {
        let title = if view.title_a {
            1
        } else if view.title_b {
            2
        } else {
            3
        };
        if TITLE.swap(title, Ordering::SeqCst) != title {
            report(
                match title {
                    1 => Step::NativeGoA,
                    2 => Step::NativeGoB,
                    _ => Step::NativeOther,
                },
                true,
            );
        }
    }
}

// Only the C4-guarded C8 command and the lifecycle fixture call this closed native menu helper.
pub fn c8_menu(app: &tauri::AppHandle, item: Item) -> Result<(), &'static str> {
    // Keep probe_checks' TrayState lock AND its native reads on the main thread.
    // A worker holding that lock while Menu.items waits for main deadlocks a
    // concurrent main-thread tray_update, even if nested tracking already returned.
    if objc2::MainThreadMarker::new().is_some() {
        return Err("menu_requires_worker");
    }
    let active = std::sync::Arc::new(AtomicBool::new(true));
    let pending = active.clone();
    let handle = app.clone();
    let (tx, rx) = std::sync::mpsc::sync_channel(1);
    eprintln!("C8 helper=menu edge=Dispatch");
    app.run_on_main_thread(move || {
        if !pending.load(Ordering::SeqCst) {
            return;
        }
        eprintln!("C8 helper=menu edge=MainEnter");
        let result = native(&handle, Some(item)).map(|_| ());
        eprintln!("C8 helper=menu edge=MainReturn ok={}", result.is_ok());
        let _ = tx.send(result);
    })
    .map_err(|_| "menu_dispatch")?;
    let result = rx
        .recv_timeout(std::time::Duration::from_secs(2))
        .unwrap_or(Err("menu_dispatch_timeout"));
    // Cancels queued work, not an already-entered AppKit loop. A timeout fails
    // the trial; caller must stop it, never retry or infer queue drainage.
    active.store(false, Ordering::SeqCst);
    eprintln!("C8 helper=menu edge=Return ok={}", result.is_ok());
    result
}

#[tauri::command]
pub fn g2_probe(app: tauri::AppHandle, action: Action) -> Result<View, &'static str> {
    mode(&app)
        .filter(|m| m != "paths")
        .ok_or("probe_disabled")?;
    match action {
        Action::Report { step, ok } => report(step, ok),
        Action::Read => {}
        Action::Click { item } => {
            native(&app, Some(item))?;
        }
        Action::Hide => {
            app.get_webview_window("main")
                .ok_or("window_missing")?
                .close()
                .map_err(|_| "io")?;
        }
    }
    native(&app, None)
}

pub fn inject(window: &tauri::WebviewWindow) {
    if let Some(mode) = mode(window.app_handle()).filter(|m| m != "paths") {
        let _ = window.with_webview(|native| {
            // SAFETY: live WKWebView supplied on the main thread.
            let _view = unsafe { &*native.inner().cast::<objc2_web_kit::WKWebView>() };
            report(Step::Ready, true);
        });
        assert!(window
            .eval(format!(
                "({})({mode:?})",
                include_str!("../../src/dev/g2-probe.js")
            ))
            .is_ok());
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn gate_requires_g2_identifier_fixed_mode_and_no_other_probe() {
        for mode in ["paths", "owned", "auto", "external", "quit"] {
            assert!(allowed("local.modelrouter.gui.g2-runtime", mode, false));
            for id in ["local.modelrouter.gui", "local.modelrouter.gui.g1-runtime"] {
                assert!(!allowed(id, mode, false));
            }
            assert!(!allowed("local.modelrouter.gui.g2-runtime", mode, true));
        }
        for mode in ["", "1", "exec", "https://example.com"] {
            assert!(!allowed("local.modelrouter.gui.g2-runtime", mode, false));
        }
    }

    #[test]
    fn actions_cannot_carry_arbitrary_commands_paths_or_bodies() {
        for raw in [
            r#"{"kind":"click","item":"go_a"}"#,
            r#"{"kind":"report","step":"hidden","ok":true}"#,
        ] {
            assert!(serde_json::from_str::<Action>(raw).is_ok());
        }
        for raw in [
            r#"{"kind":"exec","path":"/bin/sh"}"#,
            r#"{"kind":"click","item":"arbitrary"}"#,
            r#"{"kind":"report","step":"ready","ok":true,"body":"secret"}"#,
        ] {
            assert!(serde_json::from_str::<Action>(raw).is_err());
        }
    }
}
