//! Offline fixture tests for the fixed-item updater Keychain boundary.
//!
//! No Keychain item, credential, or App is touched: item operations use
//! in-memory stores, path checks use temporary files, and the home-override
//! test looks up only the OS account home. The production adapter is compiled
//! against `security-framework` but no test calls its Keychain methods.

#[path = "../src/error.rs"]
mod error;
#[path = "../src/update/keychain.rs"]
#[allow(dead_code)]
mod keychain;

use error::Code;
use keychain::{
    read, revoke, store, Backend, Failure, KeychainError, ReleaseToken, ACCOUNT, MAX_TOKEN_BYTES,
    SERVICE,
};
use std::cell::{Cell, RefCell};

const ITEM_NOT_FOUND: i32 = -25_300;
const USER_CANCELED: i32 = -128;
const AUTH_FAILED: i32 = -25_293;
const INTERACTION_NOT_ALLOWED: i32 = -25_308;
const NO_ACCESS_FOR_ITEM: i32 = -25_243;
const DUPLICATE_ITEM: i32 = -25_299;
const OTHER_FAILURE: i32 = -1;

const SYNTHETIC_TOKEN: &str = "ghp_synthetic-release-reader";

#[derive(Default)]
struct MemoryBackend {
    value: RefCell<Option<Vec<u8>>>,
    saves: Cell<usize>,
    removes: Cell<usize>,
    load_failure: Cell<Option<KeychainError>>,
    save_failure: Cell<Option<KeychainError>>,
    remove_failure: Cell<Option<KeychainError>>,
}

impl MemoryBackend {
    fn holding(value: &[u8]) -> Self {
        Self {
            value: RefCell::new(Some(value.to_vec())),
            ..Self::default()
        }
    }

    fn value(&self) -> Option<Vec<u8>> {
        self.value.borrow().clone()
    }

    fn fail_load(&self, status: i32) {
        self.load_failure
            .set(Some(KeychainError::from_status(status)));
    }

    fn fail_save(&self, status: i32) {
        self.save_failure
            .set(Some(KeychainError::from_status(status)));
    }

    fn fail_remove(&self, status: i32) {
        self.remove_failure
            .set(Some(KeychainError::from_status(status)));
    }
}

impl Backend for MemoryBackend {
    fn load(&self) -> Result<Option<Vec<u8>>, KeychainError> {
        match self.load_failure.get() {
            Some(error) => Err(error),
            None => Ok(self.value()),
        }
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
        if let Some(error) = self.remove_failure.get() {
            return Err(error);
        }
        if self.value.borrow_mut().take().is_none() {
            // `SecItemDelete` reports a missing item as an error.
            return Err(KeychainError::from_status(ITEM_NOT_FOUND));
        }
        self.removes.set(self.removes.get() + 1);
        Ok(())
    }
}

fn token(value: &str) -> ReleaseToken {
    ReleaseToken::new(value).expect("valid fixture token")
}

fn token_error(value: &str) -> KeychainError {
    // `ReleaseToken` deliberately has no `Debug`, so a rejected token is
    // extracted with a match rather than `unwrap_err`.
    match ReleaseToken::new(value) {
        Ok(_) => panic!("expected an invalid token"),
        Err(error) => error,
    }
}

fn read_error(backend: &MemoryBackend) -> KeychainError {
    match read(backend) {
        Ok(_) => panic!("expected a Keychain read error"),
        Err(error) => error,
    }
}

#[test]
fn fixed_item_identity_cannot_be_selected_by_a_caller() {
    assert_eq!(SERVICE, "local.modelrouter.gui");
    assert_eq!(ACCOUNT, "private-release-reader");
    assert_eq!(MAX_TOKEN_BYTES, 512);
}

#[test]
fn token_accepts_bounded_ascii_graphic_text() {
    assert_eq!(token(SYNTHETIC_TOKEN).expose(), SYNTHETIC_TOKEN);
    assert_eq!(
        token("!\"#$%&'()*+,-./:;<=>?@[\\]^_`{|}~").expose(),
        "!\"#$%&'()*+,-./:;<=>?@[\\]^_`{|}~"
    );

    let exact_bound = "a".repeat(MAX_TOKEN_BYTES);
    assert_eq!(token(&exact_bound).expose(), exact_bound);
}

#[test]
fn token_rejects_empty_oversized_and_non_graphic_values() {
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
        (
            "carriage\rreturn",
            "the release credential contains invalid bytes",
        ),
        (
            "tab\tseparated",
            "the release credential contains invalid bytes",
        ),
        ("caf\u{e9}", "the release credential contains invalid bytes"),
        ("nul\0byte", "the release credential contains invalid bytes"),
        ("del\u{7f}", "the release credential contains invalid bytes"),
    ];

    for (value, detail) in cases {
        let error = token_error(value);
        assert_eq!(error.failure(), Failure::Invalid);
        assert_eq!(error.code(), Code::TokenInvalid);
        assert_eq!(error.detail(), detail);
        if !value.is_empty() {
            assert!(!format!("{error}").contains(value));
            assert!(!format!("{error:?}").contains(value));
        }
    }
}

#[test]
fn token_rejection_text_is_fixed_and_never_echoes_the_value() {
    let secret = format!("{SYNTHETIC_TOKEN} trailing");
    let error = token_error(&secret);
    for rendered in [format!("{error}"), format!("{error:?}")] {
        assert!(!rendered.contains(SYNTHETIC_TOKEN));
        assert!(!rendered.contains("trailing"));
    }
}

#[test]
fn read_reports_absent_item_as_none() {
    assert!(read(&MemoryBackend::default()).unwrap().is_none());

    let backend = MemoryBackend::default();
    backend.fail_load(ITEM_NOT_FOUND);
    assert!(read(&backend).unwrap().is_none());
}

#[test]
fn read_returns_the_validated_stored_value() {
    let backend = MemoryBackend::holding(SYNTHETIC_TOKEN.as_bytes());
    let value = read(&backend).unwrap().expect("stored fixture token");
    assert_eq!(value.expose(), SYNTHETIC_TOKEN);
    assert_eq!(backend.value().as_deref(), Some(SYNTHETIC_TOKEN.as_bytes()));
}

#[test]
fn read_rejects_invalid_stored_bytes_and_returns_no_value() {
    let cases = [
        Vec::new(),
        b"two words".to_vec(),
        vec![b'a'; MAX_TOKEN_BYTES + 1],
        vec![0x7f],
        vec![0x00],
    ];

    for stored in cases {
        let backend = MemoryBackend::holding(&stored);
        let error = read_error(&backend);
        assert_eq!(error.failure(), Failure::Invalid);
        assert_eq!(error.code(), Code::TokenInvalid);
        assert_eq!(backend.value().as_deref(), Some(stored.as_slice()));
    }
}

#[test]
fn read_reports_access_failures_instead_of_absent_or_invalid() {
    let cases = [
        USER_CANCELED,
        AUTH_FAILED,
        INTERACTION_NOT_ALLOWED,
        NO_ACCESS_FOR_ITEM,
        DUPLICATE_ITEM,
        OTHER_FAILURE,
    ];

    for status in cases {
        let backend = MemoryBackend::default();
        backend.fail_load(status);
        let error = read_error(&backend);
        assert_eq!(error, KeychainError::from_status(status));
        assert_ne!(error.failure(), Failure::Missing);
        assert_ne!(error.failure(), Failure::Invalid);
    }
}

#[test]
fn store_creates_then_replaces_the_single_item() {
    let backend = MemoryBackend::default();

    store(&backend, &token("first-token")).unwrap();
    assert_eq!(backend.value().as_deref(), Some(b"first-token".as_slice()));
    assert_eq!(backend.saves.get(), 1);

    store(&backend, &token("second-token")).unwrap();
    assert_eq!(backend.value().as_deref(), Some(b"second-token".as_slice()));
    assert_eq!(backend.saves.get(), 2);

    let value = read(&backend).unwrap().expect("stored fixture token");
    assert_eq!(value.expose(), "second-token");
}

#[test]
fn store_reports_failure_without_writing_or_leaking_the_value() {
    for status in [USER_CANCELED, AUTH_FAILED, DUPLICATE_ITEM, OTHER_FAILURE] {
        let backend = MemoryBackend::default();
        backend.fail_save(status);
        let value = token(SYNTHETIC_TOKEN);

        let error = store(&backend, &value).unwrap_err();
        assert_eq!(error, KeychainError::from_status(status));
        assert_eq!(backend.value(), None);
        assert_eq!(backend.saves.get(), 0);
        assert!(!format!("{error}").contains(SYNTHETIC_TOKEN));
        assert!(!format!("{error:?}").contains(SYNTHETIC_TOKEN));
    }

    // A create-or-replace write cannot legitimately report a missing item.
    let backend = MemoryBackend::default();
    backend.fail_save(ITEM_NOT_FOUND);
    let error = store(&backend, &token(SYNTHETIC_TOKEN)).unwrap_err();
    assert_eq!(error.failure(), Failure::Unavailable);
    assert_eq!(error.code(), Code::Io);
    assert_eq!(error.detail(), "the login Keychain is unavailable");
    assert_eq!(backend.value(), None);
}

#[test]
fn revoke_removes_once_and_treats_an_absent_item_as_success() {
    let backend = MemoryBackend::default();
    revoke(&backend).unwrap();
    assert_eq!(backend.removes.get(), 0);

    let backend = MemoryBackend::holding(SYNTHETIC_TOKEN.as_bytes());
    revoke(&backend).unwrap();
    assert_eq!(backend.value(), None);
    assert_eq!(backend.removes.get(), 1);

    revoke(&backend).unwrap();
    assert_eq!(backend.removes.get(), 1);
    assert!(read(&backend).unwrap().is_none());
}

#[test]
fn revoke_propagates_failure_and_keeps_the_value() {
    for status in [
        USER_CANCELED,
        AUTH_FAILED,
        INTERACTION_NOT_ALLOWED,
        NO_ACCESS_FOR_ITEM,
        DUPLICATE_ITEM,
        OTHER_FAILURE,
    ] {
        let backend = MemoryBackend::holding(SYNTHETIC_TOKEN.as_bytes());
        backend.fail_remove(status);

        let error = revoke(&backend).unwrap_err();
        assert_eq!(error, KeychainError::from_status(status));
        assert_eq!(backend.value().as_deref(), Some(SYNTHETIC_TOKEN.as_bytes()));
    }
}

#[test]
fn status_classes_map_to_the_shared_error_vocabulary() {
    let cases = [
        (ITEM_NOT_FOUND, Failure::Missing, Code::TokenMissing),
        (USER_CANCELED, Failure::Denied, Code::TokenInvalid),
        (AUTH_FAILED, Failure::Denied, Code::TokenInvalid),
        (INTERACTION_NOT_ALLOWED, Failure::Denied, Code::TokenInvalid),
        (NO_ACCESS_FOR_ITEM, Failure::Denied, Code::TokenInvalid),
        (DUPLICATE_ITEM, Failure::Unavailable, Code::Io),
        (OTHER_FAILURE, Failure::Unavailable, Code::Io),
    ];

    for (status, failure, code) in cases {
        let error = KeychainError::from_status(status);
        assert_eq!(error.failure(), failure);
        assert_eq!(error.code(), code);
        assert!(!error.detail().is_empty());
        assert!(!format!("{error}").contains(&status.to_string()));
    }
}

#[cfg(target_os = "macos")]
mod pinned_login_store {
    use super::*;
    use keychain::{
        account_home, login_store_path, revoke_pinned, store_failure, store_pinned,
        verified_login_store, PinnedStore,
    };
    use std::cell::{Cell, RefCell};
    use std::fs;
    use std::path::Path;

    const MANUAL_LABEL: &str = "Renamed by the owner in Keychain Access";
    const MANUAL_DESCRIPTION: &str = "Owner-edited description";

    #[derive(Clone)]
    struct RenamedItem {
        service: String,
        account: String,
        label: Option<String>,
        description: Option<String>,
        secret: Vec<u8>,
    }

    #[derive(Default)]
    struct MemoryItemStore {
        item: RefCell<Option<RenamedItem>>,
        creates: Cell<usize>,
        replaces: Cell<usize>,
        deletes: Cell<usize>,
        read_denied: Cell<bool>,
        concurrent_item: Cell<Option<RenamedItem>>,
    }

    impl MemoryItemStore {
        /// One stored item whose UI metadata was renamed independently, as
        /// Keychain Access lets the user do.
        fn holding_renamed(secret: &[u8]) -> Self {
            Self {
                item: RefCell::new(Some(RenamedItem {
                    service: SERVICE.to_string(),
                    account: ACCOUNT.to_string(),
                    label: Some(MANUAL_LABEL.to_string()),
                    description: Some(MANUAL_DESCRIPTION.to_string()),
                    secret: secret.to_vec(),
                })),
                ..Self::default()
            }
        }

        fn item(&self) -> Option<RenamedItem> {
            self.item.borrow().clone()
        }
    }

    impl PinnedStore for MemoryItemStore {
        type Item = ();

        fn read_secret(&self) -> Result<Option<Vec<u8>>, KeychainError> {
            if self.find_item()?.is_none() {
                return Ok(None);
            }
            if self.read_denied.get() {
                return Err(KeychainError::from_status(AUTH_FAILED));
            }
            Ok(self.item.borrow().as_ref().map(|item| item.secret.clone()))
        }

        fn find_item(&self) -> Result<Option<()>, KeychainError> {
            let item = self.item.borrow();
            let Some(item) = item.as_ref() else {
                return Ok(None);
            };
            // The fixed item is identified only by its generic-password
            // service and account; the label and description are mutable UI
            // metadata and are not part of the match.
            if item.service != SERVICE || item.account != ACCOUNT {
                return Ok(None);
            }
            Ok(Some(()))
        }

        fn try_create(&self, secret: &[u8]) -> Result<bool, KeychainError> {
            if let Some(item) = self.concurrent_item.take() {
                *self.item.borrow_mut() = Some(item);
                return Ok(false);
            }
            *self.item.borrow_mut() = Some(RenamedItem {
                service: SERVICE.to_string(),
                account: ACCOUNT.to_string(),
                label: None,
                description: None,
                secret: secret.to_vec(),
            });
            self.creates.set(self.creates.get() + 1);
            Ok(true)
        }

        fn replace(&self, (): (), secret: &[u8]) -> Result<(), KeychainError> {
            let mut item = self.item.borrow_mut();
            let item = item.as_mut().expect("fixture item");
            item.secret = secret.to_vec();
            self.replaces.set(self.replaces.get() + 1);
            Ok(())
        }

        fn delete(&self, (): ()) -> Result<(), KeychainError> {
            self.item.borrow_mut().take();
            self.deletes.set(self.deletes.get() + 1);
            Ok(())
        }
    }

    #[test]
    fn login_store_selection_is_the_fixed_login_keychain_file() {
        let home = Path::new("/Users/example");
        assert_eq!(
            login_store_path(home).unwrap(),
            home.join("Library")
                .join("Keychains")
                .join("login.keychain-db")
        );
    }

    #[test]
    fn login_store_selection_ignores_home_overrides() {
        const CHILD: &str = "MODEL_ROUTER_KEYCHAIN_HOME_OVERRIDE_TEST";
        if let Some(override_home) = std::env::var_os(CHILD) {
            // Only resolve the path; never stat or open the account's Keychain.
            let selected = login_store_path(&account_home().expect("OS account home")).unwrap();
            assert!(
                !selected.starts_with(override_home),
                "login store was selected under an environment home override"
            );
            return;
        }

        let home = tempfile::tempdir().unwrap();
        let output = std::process::Command::new(std::env::current_exe().unwrap())
            .args([
                "--exact",
                "pinned_login_store::login_store_selection_ignores_home_overrides",
            ])
            .env_clear()
            .env(CHILD, home.path())
            .env("HOME", home.path())
            .env("CFFIXED_USER_HOME", home.path())
            .output()
            .unwrap();
        assert!(
            output.status.success(),
            "{}",
            String::from_utf8_lossy(&output.stdout)
        );
    }

    #[test]
    fn inaccessible_or_unverified_login_stores_fail_without_a_fallback() {
        for home in [Path::new(""), Path::new("relative/home"), Path::new("/")] {
            let error = match login_store_path(home) {
                Ok(path) => panic!("unexpected login store {}", path.display()),
                Err(error) => error,
            };
            assert_eq!(error.failure(), Failure::Unavailable);
            assert_eq!(error.code(), Code::Io);
            assert_eq!(error.detail(), "the login Keychain is unavailable");
        }

        let temp = tempfile::tempdir().expect("temporary home");
        let keychains = temp.path().join("Library").join("Keychains");
        fs::create_dir_all(&keychains).expect("fixture keychains directory");

        // An absent login file is a safe failure, not the default keychain.
        assert_eq!(
            verified_login_store(temp.path()).unwrap_err().failure(),
            Failure::Unavailable
        );

        // A directory at the fixed name is not the login store.
        fs::create_dir(keychains.join("login.keychain-db")).expect("fixture directory");
        assert_eq!(
            verified_login_store(temp.path()).unwrap_err().failure(),
            Failure::Unavailable
        );

        // A symlink at the fixed name is not the login store either.
        fs::remove_dir(keychains.join("login.keychain-db")).expect("fixture directory");
        let target = temp.path().join("elsewhere.keychain-db");
        fs::write(&target, b"fixture").expect("fixture target");
        std::os::unix::fs::symlink(&target, keychains.join("login.keychain-db"))
            .expect("fixture symlink");
        assert_eq!(
            verified_login_store(temp.path()).unwrap_err().failure(),
            Failure::Unavailable
        );

        // The fixed regular file is selected.
        fs::remove_file(keychains.join("login.keychain-db")).expect("fixture symlink");
        let selected = keychains.join("login.keychain-db");
        fs::write(&selected, b"fixture").expect("fixture login file");
        assert_eq!(verified_login_store(temp.path()).unwrap(), selected);
    }

    #[test]
    fn unopenable_login_store_is_unavailable_never_missing() {
        // A failed open must never look like an absent item, or the updater
        // would silently treat an inaccessible store as "no credential".
        for status in [ITEM_NOT_FOUND, DUPLICATE_ITEM, OTHER_FAILURE] {
            let error = store_failure(status);
            assert_eq!(error.failure(), Failure::Unavailable);
            assert_eq!(error.code(), Code::Io);
        }
        for status in [
            USER_CANCELED,
            AUTH_FAILED,
            INTERACTION_NOT_ALLOWED,
            NO_ACCESS_FOR_ITEM,
        ] {
            let error = store_failure(status);
            assert_eq!(error.failure(), Failure::Denied);
            assert_eq!(error.code(), Code::TokenInvalid);
        }
    }

    #[test]
    fn rotation_replaces_a_renamed_item_without_secret_read_access() {
        let store = MemoryItemStore::holding_renamed(SYNTHETIC_TOKEN.as_bytes());
        store.read_denied.set(true);
        assert_eq!(store.read_secret().unwrap_err().failure(), Failure::Denied);

        store_pinned(&store, b"rotated-release-reader").unwrap();

        // The existing item was updated in place: no second item was created
        // and the operator's label and description survived.
        assert_eq!(store.creates.get(), 0);
        assert_eq!(store.replaces.get(), 1);
        let item = store.item().expect("rotated fixture item");
        assert_eq!(item.secret.as_slice(), b"rotated-release-reader");
        assert_eq!(item.label.as_deref(), Some(MANUAL_LABEL));
        assert_eq!(item.description.as_deref(), Some(MANUAL_DESCRIPTION));
        store.read_denied.set(false);
        assert_eq!(
            store.read_secret().unwrap().as_deref(),
            Some(b"rotated-release-reader".as_slice())
        );
    }

    #[test]
    fn revocation_removes_a_renamed_item_without_secret_read_access() {
        let store = MemoryItemStore::holding_renamed(SYNTHETIC_TOKEN.as_bytes());
        store.read_denied.set(true);
        assert_eq!(store.read_secret().unwrap_err().failure(), Failure::Denied);

        revoke_pinned(&store).unwrap();
        assert_eq!(store.deletes.get(), 1);
        assert!(store.item().is_none());
        assert!(store.read_secret().unwrap().is_none());

        // The second revoke sees an absent item and is already successful.
        revoke_pinned(&store).unwrap();
        assert_eq!(store.deletes.get(), 1);
    }

    #[test]
    fn creation_omits_ui_metadata_and_happens_only_when_absent() {
        let store = MemoryItemStore::default();

        store_pinned(&store, b"first-token").unwrap();
        assert_eq!(store.creates.get(), 1);
        assert_eq!(store.replaces.get(), 0);
        let item = store.item().expect("created fixture item");
        assert_eq!(item.label, None);
        assert_eq!(item.description, None);
        assert_eq!(item.service, SERVICE);
        assert_eq!(item.account, ACCOUNT);
    }

    #[test]
    fn create_race_rotates_the_winning_item_without_read_access() {
        let store = MemoryItemStore::default();
        let winner = MemoryItemStore::holding_renamed(b"concurrent-token");
        store.concurrent_item.set(winner.item());
        store.read_denied.set(true);

        store_pinned(&store, b"rotated-release-reader").unwrap();

        let item = store.item().expect("rotated fixture item");
        assert_eq!(item.secret, b"rotated-release-reader");
        assert_eq!(item.label.as_deref(), Some(MANUAL_LABEL));
        assert_eq!(store.creates.get(), 0);
        assert_eq!(store.replaces.get(), 1);
    }
}
