//! Native operator authorization for the private release reader credential.
//!
//! This module is deliberately not declared in `main.rs`: it exposes no Tauri
//! command, IPC, launcher or WebView entry, so no WebView value can supply,
//! read, replace or cancel the credential. The updater call site that consumes
//! this entry is a later slice, and the pure contract is compiled by the
//! dedicated `tests/update_authorization.rs` fixture target.
//!
//! The entry shows one native AppKit sheet with a secure text field (not the
//! WebView), then routes the operator's own input through the existing
//! [`super::keychain`] contract into the fixed app-scoped login-Keychain item.
//! The plaintext exists only between the AppKit field, this module's stack and
//! the Security.framework write: it is never an IPC argument, a return value, a
//! serialized value, a log line, an argv entry, an environment variable or a
//! file, and only [`Outcome`] (which carries no value) leaves this module.
//!
//! Approval and cancellation are native and distinct: the prompt's own first
//! button stores, its second button (and Escape) cancels without a Keychain
//! write, and any other response is a fixed failure rather than an implicit
//! approval. Fixtures never open the prompt, touch a Keychain item or invoke
//! the AppKit/Keychain adapters; they exercise only the pure decision and the
//! injected-backend store step.

use super::keychain::{self, KeychainError, ReleaseToken};
use crate::error::Code;
use std::{error::Error, fmt};

/// The alert's return code for the first button in the order it was added.
/// AppKit documents this value; naming it here keeps the decision testable.
pub(crate) const APPROVE_RESPONSE: isize = 1000;
/// The alert's return code for the second button in the order it was added.
pub(crate) const CANCEL_RESPONSE: isize = 1001;

const INTERRUPTED_DETAIL: &str = "the secure authorization prompt could not complete";
#[cfg(not(target_os = "macos"))]
const UNAVAILABLE_DETAIL: &str = "native operator authorization is unavailable";

/// The only result a completed prompt can report. Neither variant carries the
/// entered value.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub(crate) enum Outcome {
    /// The operator approved and the credential is now in the fixed item.
    Stored,
    /// The operator dismissed the prompt; no Keychain write was attempted.
    Cancelled,
}

/// A local error with the repository's shared error vocabulary and a fixed,
/// non-sensitive explanation. No credential value enters this type.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub(crate) struct PromptError {
    code: Code,
    detail: &'static str,
}

impl PromptError {
    fn new(code: Code, detail: &'static str) -> Self {
        Self { code, detail }
    }

    fn interrupted() -> Self {
        Self::new(Code::Io, INTERRUPTED_DETAIL)
    }

    /// The Keychain contract already reports a fixed failure class and detail;
    /// this preserves both instead of inventing a second vocabulary.
    fn from_keychain(error: KeychainError) -> Self {
        Self::new(error.code(), error.detail())
    }

    pub(crate) fn code(self) -> Code {
        self.code
    }

    pub(crate) fn detail(self) -> &'static str {
        self.detail
    }
}

impl fmt::Display for PromptError {
    fn fmt(&self, formatter: &mut fmt::Formatter<'_>) -> fmt::Result {
        write!(formatter, "{}: {}", self.code, self.detail)
    }
}

impl Error for PromptError {}

/// The prompt's own approval/cancellation decision. Only the button added first
/// approves; the next one cancels. Any other response is a fixed failure, so an
/// unexpected dismissal can never look like approval.
pub(crate) fn approve(response: isize) -> Result<bool, PromptError> {
    match response {
        APPROVE_RESPONSE => Ok(true),
        CANCEL_RESPONSE => Ok(false),
        _ => Err(PromptError::interrupted()),
    }
}

/// Validate and store a value the operator supplied in the native secure field.
/// Kept separate from the AppKit boundary so fixtures can prove the store step
/// with an in-memory backend.
pub(crate) fn persist(backend: &impl keychain::Backend, secret: &str) -> Result<(), PromptError> {
    let token = ReleaseToken::new(secret).map_err(PromptError::from_keychain)?;
    keychain::store(backend, &token).map_err(PromptError::from_keychain)
}

/// Ask the operator for the fine-grained read-only release reader credential
/// with a native secure prompt, then store it in the fixed app-scoped item.
///
/// The caller supplies no credential, service, account or response. A native
/// cancellation is `Ok(Outcome::Cancelled)`; a refused, interrupted or invalid
/// entry is a [`PromptError`] with a fixed detail. Call this from the updater
/// flow on the async runtime; AppKit work is dispatched to the main thread.
#[cfg(target_os = "macos")]
pub(crate) async fn prompt_and_store(app: &tauri::AppHandle) -> Result<Outcome, PromptError> {
    let Some(secret) = collect(app).await? else {
        return Ok(Outcome::Cancelled);
    };
    persist(&keychain::LoginKeychain, &secret)?;
    Ok(Outcome::Stored)
}

#[cfg(not(target_os = "macos"))]
pub(crate) async fn prompt_and_store(_: &tauri::AppHandle) -> Result<Outcome, PromptError> {
    Err(PromptError::new(Code::Unsupported, UNAVAILABLE_DETAIL))
}

/// Present the modal secure field as a sheet on the app's main window and
/// resolve with the entered value (`Some`) or a native cancellation (`None`).
///
/// A sheet returns immediately instead of running a nested app-modal loop on
/// the dispatched main-thread closure.
#[cfg(target_os = "macos")]
async fn collect(app: &tauri::AppHandle) -> Result<Option<String>, PromptError> {
    use block2::RcBlock;
    use objc2::MainThreadMarker;
    use objc2_app_kit::{NSAlert, NSAlertStyle, NSSecureTextField, NSWindow};
    use objc2_foundation::{NSPoint, NSRect, NSSize, NSString};
    use std::cell::RefCell;
    use tauri::Manager;

    const FIELD_WIDTH: f64 = 360.0;
    const FIELD_HEIGHT: f64 = 24.0;

    let (tx, rx) = tokio::sync::oneshot::channel();
    let handle = app.clone();
    app.run_on_main_thread(move || {
        let Some(mtm) = MainThreadMarker::new() else {
            let _ = tx.send(Err(PromptError::interrupted()));
            return;
        };
        let native = handle
            .get_webview_window("main")
            .and_then(|window| window.ns_window().ok());
        let Some(native) = native else {
            let _ = tx.send(Err(PromptError::interrupted()));
            return;
        };
        // The parent is the app's live main window; all AppKit access stays on
        // the main thread.
        let window = unsafe { &*native.cast::<NSWindow>() };

        let alert = NSAlert::new(mtm);
        alert.setMessageText(&NSString::from_str("更新需要私有 Release 读取授权"));
        alert.setInformativeText(&NSString::from_str(
            "只输入面向本仓库 GitHub 私有 Release 的细粒度只读令牌；它只写入这台 Mac 的登录钥匙串，不经过网页、日志、命令行或环境变量。",
        ));
        alert.setAlertStyle(NSAlertStyle::Warning);

        let field = NSSecureTextField::new(mtm);
        field.setFrame(NSRect::new(
            NSPoint::new(0.0, 0.0),
            NSSize::new(FIELD_WIDTH, FIELD_HEIGHT),
        ));
        alert.setAccessoryView(Some(&field));

        // The alert identifies its buttons by the order they were added, so the
        // first approval button must stay first and the cancel button second.
        // The localized title alone does not inherit AppKit's escape-key
        // behavior, so bind Escape explicitly.
        alert.addButtonWithTitle(&NSString::from_str("授权"));
        let cancel = alert.addButtonWithTitle(&NSString::from_str("取消"));
        cancel.setKeyEquivalent(&NSString::from_str("\u{1b}"));
        // Typing should go straight into the secure field, not the buttons.
        alert.window().setInitialFirstResponder(Some(&field));

        let sender = RefCell::new(Some(tx));
        let retained = alert.clone();
        let callback = RcBlock::new(move |response: isize| {
            // AppKit keeps this handler only while the sheet is presented;
            // holding the alert here keeps its window (the sheet) alive until
            // the operator answers, as the config picker does.
            let _keep_alive = &retained;
            let Some(tx) = sender.borrow_mut().take() else {
                return;
            };
            let result = match approve(response) {
                Ok(true) => {
                    let secret = field.stringValue().to_string();
                    // The field no longer needs to retain what was read.
                    field.setStringValue(&NSString::from_str(""));
                    Ok(Some(secret))
                }
                Ok(false) => Ok(None),
                Err(error) => Err(error),
            };
            let _ = tx.send(result);
        });
        alert.beginSheetModalForWindow_completionHandler(window, Some(&callback));
    })
    .map_err(|_| PromptError::interrupted())?;
    rx.await.map_err(|_| PromptError::interrupted())?
}
