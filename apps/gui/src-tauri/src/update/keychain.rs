//! Fixed-item login Keychain storage for the private release reader
//! credential.
//!
//! This module exposes no Tauri command, IPC, launcher or WebView entry: its
//! only call sites are the native secure-input and updater modules. The pure
//! contract is compiled by the dedicated `tests/update_keychain.rs` fixture
//! target.
//!
//! The production adapter uses the safe `security-framework` macOS
//! file-keychain bindings, opened through the effective user's account record
//! and fixed login-Keychain file rather than the mutable default keychain or
//! default search list. The fixture targets type-check the adapter, but use
//! in-memory stores for item operations; the Security.framework calls remain
//! native-runtime-only.
//!
//! Scope: one generic-password item in the user's login Keychain with the fixed
//! application `SERVICE` and `ACCOUNT` below. No caller, environment variable,
//! configuration file or WebView value selects a service, account or keychain.
//! Every operation opens the fixed login-Keychain file and uses that exact
//! handle for find, create, update and delete; a missing, unverified or
//! unopenable login store is a fixed failure instead of a fallback to the
//! default keychain or search list. Find and update match only the stable
//! generic-password class, service and account, never the UI label or
//! description, so a manual rename in Keychain Access cannot hide the item from
//! rotation. Only reads request the stored data; updates and deletes use item
//! references. Creation omits UI-only metadata. Reads, writes and removal go
//! through `Security.framework` on macOS rather than the `security`
//! subprocess: no argv, temporary file or child process carries the credential.
//! The raw value is never formatted into an error, log, environment variable,
//! argument list or serialized value, and a stored value that violates the
//! token bound is rejected instead of being returned.
//!
//! The OS boundary is the private [`Backend`] trait: fixture tests replace it
//! with an in-memory fake and never read or write the user's Keychain. The
//! pinned-item flow shared with the macOS adapter is testable through
//! [`PinnedStore`] without executing Security.framework code.

use crate::error::Code;
use std::{error::Error, fmt};

/// The fixed login-Keychain service. This is the legacy ModelRouter identity,
/// intentionally retained so an existing `private-release-reader` credential
/// remains readable after the Sluice rename; it is not the new bundle id.
pub(crate) const SERVICE: &str = "local.modelrouter.gui";
/// The fixed account of the fine-grained read-only release reader credential.
pub(crate) const ACCOUNT: &str = "private-release-reader";
/// The same ceiling as the stable-release download token in `update::github`;
/// one credential is validated at both boundaries.
pub(crate) const MAX_TOKEN_BYTES: usize = 512;

const EMPTY: &str = "the release credential is empty";
const TOO_LARGE: &str = "the release credential exceeds its bound";
const INVALID_BYTES: &str = "the release credential contains invalid bytes";
const MISSING_DETAIL: &str = "no release credential is stored";
const DENIED_DETAIL: &str = "the login Keychain refused the release credential";
const UNAVAILABLE_DETAIL: &str = "the login Keychain is unavailable";

/// `<Security/SecBase.h>` statuses that carry no user data. The safe binding
/// exposes only a subset of these, so the stable numbers are named here.
mod status {
    pub(super) const ITEM_NOT_FOUND: i32 = -25_300;
    #[cfg(target_os = "macos")]
    pub(super) const DUPLICATE_ITEM: i32 = -25_299;
    pub(super) const USER_CANCELED: i32 = -128;
    pub(super) const AUTH_FAILED: i32 = -25_293;
    pub(super) const INTERACTION_NOT_ALLOWED: i32 = -25_308;
    pub(super) const NO_ACCESS_FOR_ITEM: i32 = -25_243;
}

/// Why the login Keychain boundary failed, independent of any OS message.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub(crate) enum Failure {
    /// No item is stored under the fixed service and account.
    Missing,
    /// macOS refused access, required interaction or the user canceled.
    Denied,
    /// The value violates the token bound.
    Invalid,
    /// Any other Security.framework failure.
    Unavailable,
}

/// A local error with the repository's shared error vocabulary and a fixed,
/// non-sensitive explanation. No credential value enters this type.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub(crate) struct KeychainError {
    failure: Failure,
    detail: &'static str,
}

impl KeychainError {
    fn new(failure: Failure, detail: &'static str) -> Self {
        Self { failure, detail }
    }

    fn missing() -> Self {
        Self::new(Failure::Missing, MISSING_DETAIL)
    }

    fn denied() -> Self {
        Self::new(Failure::Denied, DENIED_DETAIL)
    }

    fn invalid(detail: &'static str) -> Self {
        Self::new(Failure::Invalid, detail)
    }

    fn unavailable() -> Self {
        Self::new(Failure::Unavailable, UNAVAILABLE_DETAIL)
    }

    /// Classify a failed Security.framework call without retaining its message,
    /// which could carry item metadata.
    pub(crate) fn from_status(status: i32) -> Self {
        match status {
            status::ITEM_NOT_FOUND => Self::missing(),
            status::USER_CANCELED
            | status::AUTH_FAILED
            | status::INTERACTION_NOT_ALLOWED
            | status::NO_ACCESS_FOR_ITEM => Self::denied(),
            _ => Self::unavailable(),
        }
    }

    pub(crate) fn failure(self) -> Failure {
        self.failure
    }

    pub(crate) fn code(self) -> Code {
        match self.failure {
            // A missing item and an inaccessible item both require the user to
            // authorize again; a wrong or revoked value is invalid.
            Failure::Missing => Code::TokenMissing,
            Failure::Denied | Failure::Invalid => Code::TokenInvalid,
            Failure::Unavailable => Code::Io,
        }
    }

    pub(crate) fn detail(self) -> &'static str {
        self.detail
    }
}

impl fmt::Display for KeychainError {
    fn fmt(&self, formatter: &mut fmt::Formatter<'_>) -> fmt::Result {
        write!(formatter, "{}: {}", self.code(), self.detail)
    }
}

impl Error for KeychainError {}

/// A credential that satisfied the token bound.
///
/// Deliberately implements neither `Debug` nor any serialization: the only
/// accessor hands the value to the native caller that builds the
/// `Authorization` header. The value is ASCII graphic and bounded, so it
/// cannot carry a line break, whitespace or non-printable byte.
pub(crate) struct ReleaseToken(String);

impl ReleaseToken {
    /// Validate a value collected by a native secure input field.
    pub(crate) fn new(secret: &str) -> Result<Self, KeychainError> {
        Self::parse(secret.as_bytes().to_vec())
    }

    fn parse(bytes: Vec<u8>) -> Result<Self, KeychainError> {
        if bytes.is_empty() {
            return Err(KeychainError::invalid(EMPTY));
        }
        if bytes.len() > MAX_TOKEN_BYTES {
            return Err(KeychainError::invalid(TOO_LARGE));
        }
        if !bytes.iter().all(u8::is_ascii_graphic) {
            return Err(KeychainError::invalid(INVALID_BYTES));
        }
        // ASCII graphic bytes are valid UTF-8; this cannot fail.
        Ok(Self(
            String::from_utf8(bytes).map_err(|_| KeychainError::invalid(INVALID_BYTES))?,
        ))
    }

    /// The value, for the native release reader only. Never serialize, format,
    /// log or pass this to the WebView.
    pub(crate) fn expose(&self) -> &str {
        &self.0
    }
}

/// The macOS Keychain boundary. Every method addresses the fixed item above;
/// none accepts a service, account or keychain path from the caller.
pub(crate) trait Backend {
    /// The stored value, or `Ok(None)` when no item exists.
    fn load(&self) -> Result<Option<Vec<u8>>, KeychainError>;
    /// Create or replace the stored value.
    fn save(&self, secret: &[u8]) -> Result<(), KeychainError>;
    /// Remove the stored value. A missing item is already removed.
    fn remove(&self) -> Result<(), KeychainError>;
}

/// Read the fixed release credential. A missing item is `Ok(None)`, not an
/// error, so the caller can offer authorization without inventing a value.
pub(crate) fn read(backend: &impl Backend) -> Result<Option<ReleaseToken>, KeychainError> {
    match backend.load() {
        Ok(None) => Ok(None),
        Ok(Some(bytes)) => ReleaseToken::parse(bytes).map(Some),
        Err(error) if error.failure() == Failure::Missing => Ok(None),
        Err(error) => Err(error),
    }
}

/// Store a credential that already passed the token bound.
pub(crate) fn store(backend: &impl Backend, token: &ReleaseToken) -> Result<(), KeychainError> {
    match backend.save(token.expose().as_bytes()) {
        Ok(()) => Ok(()),
        // A create-or-replace cannot legitimately report a missing item; do
        // not surface a fixed "missing" detail for a failed write.
        Err(error) if error.failure() == Failure::Missing => Err(KeychainError::unavailable()),
        Err(error) => Err(error),
    }
}

/// Remove the fixed release credential; an absent item is already revoked.
pub(crate) fn revoke(backend: &impl Backend) -> Result<(), KeychainError> {
    match backend.remove() {
        Ok(()) => Ok(()),
        Err(error) if error.failure() == Failure::Missing => Ok(()),
        Err(error) => Err(error),
    }
}

/// The real login-Keychain item. The safe binding owns Core Foundation
/// lifetimes; this module holds no raw handles.
///
/// Each operation opens the verified login-Keychain file, so create, find,
/// update and delete address that exact store. The adapter is compiled by the
/// fixture target too, so its Security.framework calls are type-checked against
/// the direct dependency; no fixture invokes it.
#[cfg(target_os = "macos")]
pub(crate) struct LoginKeychain;

#[cfg(target_os = "macos")]
impl Backend for LoginKeychain {
    fn load(&self) -> Result<Option<Vec<u8>>, KeychainError> {
        LoginFile::verified()?.read_secret()
    }

    fn save(&self, secret: &[u8]) -> Result<(), KeychainError> {
        store_pinned(&LoginFile::verified()?, secret)
    }

    fn remove(&self) -> Result<(), KeychainError> {
        revoke_pinned(&LoginFile::verified()?)
    }
}

/// The item-level operations of one pinned login Keychain. The macOS adapter
/// implements this against the verified file; offline fixtures implement it
/// in memory. No method accepts a service, account, keychain or UI attribute:
/// the implementation uses only [`SERVICE`] and [`ACCOUNT`] to identify the
/// single fixed item.
#[cfg(target_os = "macos")]
pub(crate) trait PinnedStore {
    /// A handle to the one fixed item.
    type Item;

    /// Return the stored secret only for a read, or `None` when absent.
    fn read_secret(&self) -> Result<Option<Vec<u8>>, KeychainError>;
    /// Find a handle without requesting stored data, or `None` when absent.
    fn find_item(&self) -> Result<Option<Self::Item>, KeychainError>;
    /// Create the item; `false` means another writer already created it.
    fn try_create(&self, secret: &[u8]) -> Result<bool, KeychainError>;
    /// Replace only the secret of the referenced item.
    fn replace(&self, item: Self::Item, secret: &[u8]) -> Result<(), KeychainError>;
    /// Remove the referenced item.
    fn delete(&self, item: Self::Item) -> Result<(), KeychainError>;
}

/// Create the fixed item only when it is absent; otherwise replace only the
/// secret of the item found by the stable service and account. The label and
/// description are never part of the match or the replacement.
#[cfg(target_os = "macos")]
pub(crate) fn store_pinned(store: &impl PinnedStore, secret: &[u8]) -> Result<(), KeychainError> {
    if let Some(item) = store.find_item()? {
        return store.replace(item, secret);
    }
    if store.try_create(secret)? {
        return Ok(());
    }
    // Another writer created it after the lookup. Rotate the winning item
    // through its reference, with no read of its data.
    let item = store.find_item()?.ok_or_else(KeychainError::unavailable)?;
    store.replace(item, secret)
}

/// Remove the fixed item from its pinned store. An absent item is already
/// revoked.
#[cfg(target_os = "macos")]
pub(crate) fn revoke_pinned(store: &impl PinnedStore) -> Result<(), KeychainError> {
    match store.find_item()? {
        Some(item) => store.delete(item),
        None => Ok(()),
    }
}

/// The verified login-Keychain file path or a fixed unavailable failure.
#[cfg(target_os = "macos")]
fn login_path() -> Result<std::path::PathBuf, KeychainError> {
    let home = account_home().ok_or_else(KeychainError::unavailable)?;
    verified_login_store(&home)
}

/// The effective user's home from the OS account record, never the process
/// environment. An unsuccessful lookup has no fallback.
#[cfg(target_os = "macos")]
pub(crate) fn account_home() -> Option<std::path::PathBuf> {
    use std::{ffi::OsStr, mem::MaybeUninit, os::unix::ffi::OsStrExt, ptr};

    let mut buffer = [0 as libc::c_char; 4096];
    let mut record = MaybeUninit::<libc::passwd>::uninit();
    let mut result = ptr::null_mut();
    // getpwuid_r fills the supplied record and uses the buffer for its strings.
    let status = unsafe {
        libc::getpwuid_r(
            libc::geteuid(),
            record.as_mut_ptr(),
            buffer.as_mut_ptr(),
            buffer.len(),
            &mut result,
        )
    };
    if status != 0 || result.is_null() {
        return None;
    }
    // Success with a non-null result initializes the record; pw_dir remains
    // valid until the buffer goes out of scope.
    let home = unsafe { record.assume_init() }.pw_dir;
    if home.is_null() {
        return None;
    }
    let bytes = unsafe { std::ffi::CStr::from_ptr(home) }.to_bytes();
    Some(std::path::PathBuf::from(OsStr::from_bytes(bytes)))
}

/// The fixed login-Keychain file name on macOS. The file-keychain API addresses
/// this file directly, so the item stays in the local login store; the API has
/// no synchronized-store variant, and the mutable default keychain and default
/// search list are never consulted.
#[cfg(target_os = "macos")]
const LOGIN_KEYCHAIN_FILE: &str = "login.keychain-db";

/// The login-Keychain file inside a user's home directory. A relative or root
/// home cannot name the user's store, so it fails instead of guessing.
#[cfg(target_os = "macos")]
pub(crate) fn login_store_path(
    home: &std::path::Path,
) -> Result<std::path::PathBuf, KeychainError> {
    if !home.is_absolute() || home == std::path::Path::new("/") {
        return Err(KeychainError::unavailable());
    }
    Ok(home
        .join("Library")
        .join("Keychains")
        .join(LOGIN_KEYCHAIN_FILE))
}

/// Verify that the fixed login-Keychain path is an existing regular file. A
/// symlink, directory, or absent file is not the login store and fails without
/// falling back to another keychain.
#[cfg(target_os = "macos")]
pub(crate) fn verified_login_store(
    home: &std::path::Path,
) -> Result<std::path::PathBuf, KeychainError> {
    let path = login_store_path(home)?;
    let metadata = std::fs::symlink_metadata(&path).map_err(|_| KeychainError::unavailable())?;
    if !metadata.file_type().is_file() {
        return Err(KeychainError::unavailable());
    }
    Ok(path)
}

/// The exact item operations against one verified login-Keychain handle.
#[cfg(target_os = "macos")]
struct LoginFile {
    keychain: security_framework::os::macos::keychain::SecKeychain,
}

#[cfg(target_os = "macos")]
impl LoginFile {
    /// Open the verified login-Keychain file. Every item call below uses this
    /// handle, so add, find, update and delete cannot address a different
    /// store.
    fn verified() -> Result<Self, KeychainError> {
        let path = login_path()?;
        let keychain = security_framework::os::macos::keychain::SecKeychain::open(path)
            .map_err(|error| store_failure(error.code()))?;
        Ok(Self { keychain })
    }
}

#[cfg(target_os = "macos")]
impl PinnedStore for LoginFile {
    type Item = security_framework::os::macos::keychain_item::SecKeychainItem;

    fn read_secret(&self) -> Result<Option<Vec<u8>>, KeychainError> {
        match self.keychain.find_generic_password(SERVICE, ACCOUNT) {
            Ok((secret, _)) => Ok(Some(secret.as_ref().to_vec())),
            Err(error) if error.code() == status::ITEM_NOT_FOUND => Ok(None),
            Err(error) => Err(KeychainError::from_status(error.code())),
        }
    }

    fn find_item(&self) -> Result<Option<Self::Item>, KeychainError> {
        use security_framework::item::{ItemClass, ItemSearchOptions, Reference, SearchResult};

        // The explicit search list pins the file keychain. kSecReturnRef alone
        // finds the item without requesting password data or UI attributes.
        match ItemSearchOptions::new()
            .keychains(std::slice::from_ref(&self.keychain))
            .class(ItemClass::generic_password())
            .service(SERVICE)
            .account(ACCOUNT)
            .load_refs(true)
            .search()
        {
            Ok(mut items) if items.len() == 1 => match items.pop() {
                Some(SearchResult::Ref(Reference::KeychainItem(item))) => Ok(Some(item)),
                _ => Err(KeychainError::unavailable()),
            },
            Ok(_) => Err(KeychainError::unavailable()),
            Err(error) if error.code() == status::ITEM_NOT_FOUND => Ok(None),
            Err(error) => Err(KeychainError::from_status(error.code())),
        }
    }

    fn try_create(&self, secret: &[u8]) -> Result<bool, KeychainError> {
        // Unlike set_generic_password, add does not first retrieve existing data.
        match self.keychain.add_generic_password(SERVICE, ACCOUNT, secret) {
            Ok(()) => Ok(true),
            Err(error) if error.code() == status::DUPLICATE_ITEM => Ok(false),
            Err(error) => Err(KeychainError::from_status(error.code())),
        }
    }

    fn replace(&self, mut item: Self::Item, secret: &[u8]) -> Result<(), KeychainError> {
        // Modify only the item's data. The label and description are not
        // touched and are not used to find the item.
        item.set_password(secret)
            .map_err(|error| KeychainError::from_status(error.code()))
    }

    fn delete(&self, item: Self::Item) -> Result<(), KeychainError> {
        // `SecKeychainItemDelete` reports its status to C, and the safe binding
        // discards it. Confirm absence without requesting password data.
        item.delete();
        match self.find_item() {
            Ok(None) => Ok(()),
            Ok(Some(_)) => Err(KeychainError::unavailable()),
            Err(error) => Err(error),
        }
    }
}

/// A failure to open the fixed login store is never "missing item": the store
/// itself is unavailable, and only a denied access keeps the denial class.
#[cfg(target_os = "macos")]
pub(crate) fn store_failure(status: i32) -> KeychainError {
    match KeychainError::from_status(status).failure() {
        Failure::Denied => KeychainError::denied(),
        _ => KeychainError::unavailable(),
    }
}
