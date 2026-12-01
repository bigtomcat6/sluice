//! The one native updater public key this client trusts.
//!
//! The checked-in resource is intentionally empty until a release public key
//! is provisioned explicitly. An empty value is not a key: every caller must
//! fail closed. Never synthesize a key, fetch it with release metadata, or
//! accept one from the WebView or a URL; the future client and the release
//! verifier must both read this accessor.

/// Standard base64 of the minisign `PublicKeyBox` used by `tauri-cli` signer.
pub(crate) fn updater_public_key() -> &'static str {
    include_str!("../../resources/updater-public-key.txt")
}
