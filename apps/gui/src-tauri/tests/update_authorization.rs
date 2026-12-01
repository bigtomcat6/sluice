#![cfg(target_os = "macos")]

//! Offline fixture tests for the native operator authorization boundary.
//!
//! No prompt, App, WebView, Keychain item or credential is touched: the tests
//! substitute the in-memory [`MemoryBackend`] for the Security.framework
//! adapter and never call the production entry. They prove the pure native
//! approval/cancellation decision and the store step that the AppKit sheet and
//! `security-framework` adapter execute in the App. See
//! `src/update/authorization.rs`.

#[path = "../src/update/authorization.rs"]
mod authorization;
#[path = "../src/error.rs"]
mod error;
#[path = "../src/update/keychain.rs"]
#[allow(dead_code)]
mod keychain;

use authorization::{approve, persist, Outcome, PromptError, APPROVE_RESPONSE, CANCEL_RESPONSE};
use error::Code;
use keychain::{Backend, KeychainError, MAX_TOKEN_BYTES};
use std::cell::{Cell, RefCell};

const USER_CANCELED: i32 = -128;
const AUTH_FAILED: i32 = -25_293;
const INTERACTION_NOT_ALLOWED: i32 = -25_308;
const DUPLICATE_ITEM: i32 = -25_299;
const OTHER_FAILURE: i32 = -1;

const SYNTHETIC_TOKEN: &str = "ghp_synthetic-release-reader";

#[derive(Default)]
struct MemoryBackend {
    value: RefCell<Option<Vec<u8>>>,
    saves: Cell<usize>,
    save_failure: Cell<Option<KeychainError>>,
}

impl MemoryBackend {
    fn fail_save(&self, status: i32) {
        self.save_failure
            .set(Some(KeychainError::from_status(status)));
    }

    fn value(&self) -> Option<Vec<u8>> {
        self.value.borrow().clone()
    }
}

impl Backend for MemoryBackend {
    fn load(&self) -> Result<Option<Vec<u8>>, KeychainError> {
        Ok(self.value())
    }

    fn save(&self, secret: &[u8]) -> Result<(), KeychainError> {
        if let Some(error) = self.save_failure.get() {
            return Err(error);
        }
        *self.value.borrow_mut() = Some(secret.to_vec());
        self.saves.set(self.saves.get() + 1);
        Ok(())
    }

    fn remove(&self) -> Result<(), KeychainError> {
        if self.value.borrow_mut().take().is_none() {
            return Err(KeychainError::from_status(-25_300));
        }
        Ok(())
    }
}

/// Compile-only proof of the production caller signature and result shape.
/// This function is never called; fixtures must not open the native prompt or
/// read a Keychain item.
#[allow(dead_code)]
async fn caller_signature(app: &tauri::AppHandle) -> Result<Outcome, PromptError> {
    authorization::prompt_and_store(app).await
}

#[test]
fn native_buttons_decide_approval_and_cancellation() {
    // The named values must track AppKit's documented NSAlert return codes.
    assert_eq!(APPROVE_RESPONSE, objc2_app_kit::NSAlertFirstButtonReturn);
    assert_eq!(CANCEL_RESPONSE, objc2_app_kit::NSAlertSecondButtonReturn);

    assert_eq!(approve(APPROVE_RESPONSE), Ok(true));
    assert_eq!(approve(CANCEL_RESPONSE), Ok(false));

    // Escape/ordinary dismissal of the alert is the second button, while any
    // other response is a failure rather than an implicit approval.
    for response in [0, 999, 1002, -1000, -1001] {
        let error = match approve(response) {
            Ok(_) => panic!("unexpected response must not approve"),
            Err(error) => error,
        };
        assert_eq!(error.code(), Code::Io);
        assert_eq!(
            error.detail(),
            "the secure authorization prompt could not complete"
        );
        assert!(!format!("{error}").contains(&response.to_string()));
        assert!(!format!("{error:?}").contains(&response.to_string()));
    }
}

#[test]
fn approval_stores_exactly_the_bounded_operator_value() {
    let backend = MemoryBackend::default();
    persist(&backend, SYNTHETIC_TOKEN).unwrap();

    assert_eq!(backend.saves.get(), 1);
    assert_eq!(backend.value().as_deref(), Some(SYNTHETIC_TOKEN.as_bytes()));
}

#[test]
fn invalid_operator_values_fail_before_the_keychain_write() {
    let oversized = "a".repeat(MAX_TOKEN_BYTES + 1);
    let cases = [
        ("", "the release credential is empty"),
        (
            oversized.as_str(),
            "the release credential exceeds its bound",
        ),
        ("two words", "the release credential contains invalid bytes"),
        (
            "line\nbreak",
            "the release credential contains invalid bytes",
        ),
        ("caf\u{e9}", "the release credential contains invalid bytes"),
        ("nul\0byte", "the release credential contains invalid bytes"),
    ];

    for (value, detail) in cases {
        let backend = MemoryBackend::default();
        let error = match persist(&backend, value) {
            Ok(()) => panic!("expected the native store step to reject the value"),
            Err(error) => error,
        };
        assert_eq!(error.code(), Code::TokenInvalid);
        assert_eq!(error.detail(), detail);
        assert_eq!(backend.saves.get(), 0);
        assert_eq!(backend.value(), None);
        if !value.is_empty() {
            assert!(!format!("{error}").contains(value));
            assert!(!format!("{error:?}").contains(value));
        }
    }
}

#[test]
fn keychain_refusal_is_reported_with_a_fixed_detail_and_no_value() {
    for status in [
        USER_CANCELED,
        AUTH_FAILED,
        INTERACTION_NOT_ALLOWED,
        DUPLICATE_ITEM,
        OTHER_FAILURE,
    ] {
        let backend = MemoryBackend::default();
        backend.fail_save(status);

        let error = match persist(&backend, SYNTHETIC_TOKEN) {
            Ok(()) => panic!("expected the injected Keychain write to fail"),
            Err(error) => error,
        };
        assert_eq!(error.code(), KeychainError::from_status(status).code());
        assert_eq!(error.detail(), KeychainError::from_status(status).detail());
        assert_eq!(backend.saves.get(), 0);
        assert_eq!(backend.value(), None);
        assert!(!format!("{error}").contains(SYNTHETIC_TOKEN));
        assert!(!format!("{error:?}").contains(SYNTHETIC_TOKEN));
    }
}

#[test]
fn the_operator_result_carries_no_credential() {
    // Neither variant can hold a value; this is a shape check, not a value
    // round trip.
    assert_eq!(Outcome::Stored, Outcome::Stored);
    assert_eq!(Outcome::Cancelled, Outcome::Cancelled);
    assert_ne!(Outcome::Stored, Outcome::Cancelled);
    assert!(!format!("{:?}", Outcome::Stored).contains(SYNTHETIC_TOKEN));
}
