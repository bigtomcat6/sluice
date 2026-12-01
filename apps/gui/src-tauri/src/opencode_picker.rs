use crate::error::Code;
#[cfg(target_os = "macos")]
use std::path::Path;
use std::path::PathBuf;

#[derive(Clone, Copy)]
pub enum PickerMode {
    OpenExisting,
    SaveDestination,
}

#[cfg(target_os = "macos")]
fn configure_panel(panel: &objc2_app_kit::NSSavePanel, initial: &Path, mode: PickerMode) {
    use objc2_foundation::{NSArray, NSString, NSURL};
    use objc2_uniform_type_identifiers::{UTType, UTTypeJSON};

    // UTTypeJSON covers .json. A dynamic type covers .jsonc while keeping the
    // system picker from accepting unrelated file types.
    let jsonc = UTType::typeWithFilenameExtension(&NSString::from_str("jsonc"));
    let mut types: Vec<&UTType> = vec![unsafe { UTTypeJSON }];
    if let Some(jsonc) = &jsonc {
        types.push(jsonc);
    }
    panel.setAllowedContentTypes(&NSArray::from_slice(&types));
    panel.setAllowsOtherFileTypes(false);
    panel.setCanCreateDirectories(false);
    panel.setExtensionHidden(false);
    panel.setShowsHiddenFiles(true);
    panel.setShowsTagField(false);
    if let Some(parent) = initial.parent().and_then(|p| p.to_str()) {
        panel.setDirectoryURL(Some(&NSURL::fileURLWithPath_isDirectory(
            &NSString::from_str(parent),
            true,
        )));
    }
    match mode {
        PickerMode::OpenExisting => {
            panel.setPrompt(Some(&NSString::from_str("打开")));
            panel.setMessage(Some(&NSString::from_str(
                "选择已有的 JSON 或 JSONC 配置文件；稍后预览并确认写入。",
            )));
        }
        PickerMode::SaveDestination => {
            panel.setPrompt(Some(&NSString::from_str("选择位置")));
            panel.setMessage(Some(&NSString::from_str(
                "选择新建 JSON 或 JSONC 配置文件的位置；这里只选择位置，稍后预览并确认写入。",
            )));
            if let Some(name) = initial.file_name().and_then(|p| p.to_str()) {
                panel.setNameFieldStringValue(&NSString::from_str(name));
            }
        }
    }
}

#[cfg(target_os = "macos")]
fn selected_path(
    panel: &objc2_app_kit::NSSavePanel,
    response: isize,
) -> Result<Option<PathBuf>, Code> {
    use objc2_app_kit::{NSModalResponseCancel, NSModalResponseOK};

    if response == NSModalResponseOK {
        panel
            .URL()
            .and_then(|url| url.path())
            .map(|path| Some(PathBuf::from(path.to_string())))
            .ok_or(Code::ConfigInvalid)
    } else if response == NSModalResponseCancel {
        Ok(None)
    } else {
        Err(Code::Io)
    }
}

#[cfg(target_os = "macos")]
pub async fn choose_config_file(
    app: &tauri::AppHandle,
    initial: PathBuf,
    mode: PickerMode,
) -> Result<Option<PathBuf>, Code> {
    use block2::RcBlock;
    use objc2::MainThreadMarker;
    use objc2_app_kit::{NSOpenPanel, NSSavePanel, NSWindow};
    use std::cell::RefCell;
    use tauri::Manager;

    let (tx, rx) = tokio::sync::oneshot::channel();
    let handle = app.clone();
    app.run_on_main_thread(move || {
        let Some(mtm) = MainThreadMarker::new() else {
            let _ = tx.send(Err(Code::Io));
            return;
        };
        let native = handle
            .get_webview_window("main")
            .and_then(|w| w.ns_window().ok());
        let Some(native) = native else {
            let _ = tx.send(Err(Code::Io));
            return;
        };
        // The parent is the app's live main window; all AppKit access stays on main.
        let window = unsafe { &*native.cast::<NSWindow>() };
        match mode {
            PickerMode::OpenExisting => {
                let panel = NSOpenPanel::openPanel(mtm);
                configure_panel(&panel, &initial, mode);
                panel.setCanChooseFiles(true);
                panel.setCanChooseDirectories(false);
                panel.setAllowsMultipleSelection(false);
                let selected_panel = panel.clone();
                let sender = RefCell::new(Some(tx));
                let callback = RcBlock::new(move |response| {
                    let result = selected_path(&selected_panel, response);
                    if let Some(tx) = sender.borrow_mut().take() {
                        let _ = tx.send(result);
                    }
                });
                // A sheet returns immediately, avoiding a nested Tao event loop / runtime lock.
                panel.beginSheetModalForWindow_completionHandler(window, &callback);
            }
            PickerMode::SaveDestination => {
                let panel = NSSavePanel::savePanel(mtm);
                configure_panel(&panel, &initial, mode);
                let selected_panel = panel.clone();
                let sender = RefCell::new(Some(tx));
                let callback = RcBlock::new(move |response| {
                    let result = selected_path(&selected_panel, response);
                    if let Some(tx) = sender.borrow_mut().take() {
                        let _ = tx.send(result);
                    }
                });
                // A sheet returns immediately, avoiding a nested Tao event loop / runtime lock.
                panel.beginSheetModalForWindow_completionHandler(window, &callback);
            }
        }
    })
    .map_err(|_| Code::Io)?;
    rx.await.map_err(|_| Code::Io)?
}

#[cfg(not(target_os = "macos"))]
pub async fn choose_config_file(
    _: &tauri::AppHandle,
    _: PathBuf,
    _: PickerMode,
) -> Result<Option<PathBuf>, Code> {
    Err(Code::OpenUnavailable)
}

#[cfg(target_os = "macos")]
thread_local! {
    // AppKit panels are main-thread objects. A cancellation request only posts
    // a main-thread closure that closes the exact sheet registered here.
    static PANELS: std::cell::RefCell<
        std::collections::BTreeMap<u64, objc2::rc::Retained<objc2_app_kit::NSSavePanel>>,
    > = const { std::cell::RefCell::new(std::collections::BTreeMap::new()) };
}

#[cfg(target_os = "macos")]
static NEXT_PANEL: std::sync::atomic::AtomicU64 = std::sync::atomic::AtomicU64::new(1);

#[cfg(target_os = "macos")]
fn close_panel(token: u64) {
    PANELS.with(|panels| {
        let Ok(mut panels) = panels.try_borrow_mut() else {
            return;
        };
        if let Some(panel) = panels.remove(&token) {
            unsafe { panel.cancel(None) };
            panel.orderOut(None);
        }
    });
}

#[cfg(target_os = "macos")]
async fn wait_cancelled(cancel: &mut tokio::sync::watch::Receiver<bool>) {
    loop {
        if *cancel.borrow() {
            return;
        }
        if cancel.changed().await.is_err() {
            return;
        }
    }
}

#[cfg(target_os = "macos")]
pub async fn choose_csv_file(
    app: &tauri::AppHandle,
    initial: PathBuf,
    cancel: tokio::sync::watch::Receiver<bool>,
) -> Result<Option<PathBuf>, Code> {
    use block2::RcBlock;
    use objc2::MainThreadMarker;
    use objc2_app_kit::{NSSavePanel, NSWindow};
    use objc2_foundation::{NSArray, NSString, NSURL};
    use objc2_uniform_type_identifiers::UTTypeCommaSeparatedText;
    use std::sync::{Arc, Mutex};
    use tauri::Manager;

    type PickerResult = Result<Option<PathBuf>, Code>;
    let (tx, rx) = tokio::sync::oneshot::channel::<PickerResult>();
    let sender = Arc::new(Mutex::new(Some(tx)));
    let token = NEXT_PANEL.fetch_add(1, std::sync::atomic::Ordering::Relaxed);
    let handle = app.clone();
    let sender_for_panel = sender.clone();
    let cancel_for_panel = cancel.clone();
    app.run_on_main_thread(move || {
        let send = |result: PickerResult| {
            if let Ok(mut slot) = sender_for_panel.lock() {
                if let Some(tx) = slot.take() {
                    let _ = tx.send(result);
                }
            }
        };
        if *cancel_for_panel.borrow() {
            send(Err(Code::ExportCancelled));
            return;
        }
        let Some(mtm) = MainThreadMarker::new() else {
            send(Err(Code::Io));
            return;
        };
        let native = handle
            .get_webview_window("main")
            .and_then(|w| w.ns_window().ok());
        let Some(native) = native else {
            send(Err(Code::Io));
            return;
        };
        // The parent is the app's live main window; all AppKit access stays on main.
        let window = unsafe { &*native.cast::<NSWindow>() };
        let panel = NSSavePanel::savePanel(mtm);
        panel.setAllowedContentTypes(&NSArray::from_slice(&[unsafe { UTTypeCommaSeparatedText }]));
        panel.setPrompt(Some(&NSString::from_str("保存 CSV")));
        panel.setMessage(Some(&NSString::from_str(
            "把当前固定范围的逻辑请求导出为 CSV；不会覆盖已有文件。",
        )));
        panel.setAllowsOtherFileTypes(false);
        panel.setCanCreateDirectories(false);
        panel.setExtensionHidden(false);
        panel.setShowsHiddenFiles(true);
        panel.setShowsTagField(false);
        if let Some(parent) = initial.parent().and_then(|p| p.to_str()) {
            panel.setDirectoryURL(Some(&NSURL::fileURLWithPath_isDirectory(
                &NSString::from_str(parent),
                true,
            )));
        }
        if let Some(name) = initial.file_name().and_then(|p| p.to_str()) {
            panel.setNameFieldStringValue(&NSString::from_str(name));
        }
        let selected_panel = panel.clone();
        PANELS.with(|panels| {
            panels
                .try_borrow_mut()
                .expect("save panel registry")
                .insert(token, panel.clone());
        });
        // Check again after registering: a cancellation that ran before this
        // closure must not leave a registered panel open.
        if *cancel_for_panel.borrow() {
            PANELS.with(|panels| {
                panels
                    .try_borrow_mut()
                    .expect("save panel registry")
                    .remove(&token);
            });
            send(Err(Code::ExportCancelled));
            return;
        }
        let callback_sender = sender_for_panel.clone();
        let callback = RcBlock::new(move |response| {
            PANELS.with(|panels| {
                if let Ok(mut panels) = panels.try_borrow_mut() {
                    panels.remove(&token);
                }
            });
            let result = selected_path(&selected_panel, response);
            if let Ok(mut slot) = callback_sender.lock() {
                if let Some(tx) = slot.take() {
                    let _ = tx.send(result);
                }
            }
        });
        // A sheet returns immediately, avoiding a nested Tao event loop / runtime lock.
        panel.beginSheetModalForWindow_completionHandler(window, &callback);
    })
    .map_err(|_| Code::Io)?;

    let cancel_app = app.clone();
    let cancel_sender = sender.clone();
    let cancel_task = tauri::async_runtime::spawn(async move {
        let mut cancel = cancel;
        wait_cancelled(&mut cancel).await;
        // Consume the one-shot result first; a late AppKit callback then cannot
        // reopen or publish anything for a cancelled reservation.
        if let Ok(mut slot) = cancel_sender.lock() {
            if let Some(tx) = slot.take() {
                let _ = tx.send(Err(Code::ExportCancelled));
            }
        }
        let _ = cancel_app.run_on_main_thread(move || close_panel(token));
    });
    let result = rx.await.map_err(|_| Code::Io)?;
    cancel_task.abort();
    result
}

#[cfg(not(target_os = "macos"))]
pub async fn choose_csv_file(
    _: &tauri::AppHandle,
    _: PathBuf,
    _: tokio::sync::watch::Receiver<bool>,
) -> Result<Option<PathBuf>, Code> {
    Err(Code::ExportUnavailable)
}
