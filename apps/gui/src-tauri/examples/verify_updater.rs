//! Offline release verifier for the exact updater archive and signature.
//!
//! This target is not part of the App. It reuses the crate's private streaming
//! verifier through `#[path]`, so the bytes published by the release hook are
//! checked by the same code the future native client will call. The trusted
//! key is the one checked-in accessor (`src/update/trusted_key.rs`), not an
//! argument, an environment variable, release metadata or a URL. Until that
//! resource is provisioned explicitly it is empty and every mode fails closed.
//!
//! Usage:
//!   verify_updater --self-check
//!   verify_updater <archive> <signature> <version> <file-name>
//!
//! Exit status is zero only after the archive, signature, prehashed minisign
//! box, globally signed trusted comment, version and archive name all pass.
//! Failures print one fixed `verify_updater_error=<code>` line to stderr and
//! never echo key, signature or release metadata.

#[allow(dead_code)]
#[path = "../src/error.rs"]
mod error;
#[allow(dead_code)]
#[path = "../src/update/signature.rs"]
mod signature;
#[path = "../src/update/trusted_key.rs"]
mod trusted_key;

use signature::{ExpectedArchive, TrustedKey};
use std::{
    env,
    ffi::OsString,
    fs::{File, OpenOptions},
    io::Read,
    os::unix::fs::OpenOptionsExt,
    path::Path,
    process::ExitCode,
};

const PIN_UNCONFIGURED: &str = "updater_pin_unconfigured";
const PIN_INVALID: &str = "updater_pin_invalid";
const VERIFICATION_FAILED: &str = "updater_verification_failed";
const USAGE_INVALID: &str = "updater_verifier_usage";

fn main() -> ExitCode {
    let mut args = env::args_os();
    let _program = args.next();
    let rest: Vec<OsString> = args.collect();
    if rest.len() == 1 && rest[0].to_str() == Some("--self-check") {
        return match load_key() {
            Ok(_) => success(),
            Err(code) => fail(code),
        };
    }
    if rest.len() != 4 {
        return fail(USAGE_INVALID);
    }
    let Some(version) = rest[2].to_str() else {
        return fail(USAGE_INVALID);
    };
    let Some(file_name) = rest[3].to_str() else {
        return fail(USAGE_INVALID);
    };
    match verify(Path::new(&rest[0]), Path::new(&rest[1]), version, file_name) {
        Ok(()) => success(),
        Err(code) => fail(code),
    }
}

fn verify(
    archive: &Path,
    signature_path: &Path,
    version: &str,
    file_name: &str,
) -> Result<(), &'static str> {
    let key = load_key()?;
    let signature = read_signature(signature_path)?;
    let expected = ExpectedArchive::new(version, file_name).map_err(|_| VERIFICATION_FAILED)?;
    let file = open_regular(archive)?;
    key.verify_archive(file, &signature, &expected)
        .map_err(|_| VERIFICATION_FAILED)?;
    Ok(())
}

fn load_key() -> Result<TrustedKey, &'static str> {
    let encoded = trusted_key::updater_public_key();
    if encoded.trim().is_empty() {
        return Err(PIN_UNCONFIGURED);
    }
    TrustedKey::from_base64(encoded).map_err(|_| PIN_INVALID)
}

fn read_signature(path: &Path) -> Result<Vec<u8>, &'static str> {
    let mut file = open_regular(path)?;
    let length = file.metadata().map_err(|_| VERIFICATION_FAILED)?.len();
    if length == 0 || length > signature::MAX_SIGNATURE_BYTES as u64 {
        return Err(VERIFICATION_FAILED);
    }
    let mut bytes = Vec::with_capacity(length as usize);
    file.by_ref()
        .take(length + 1)
        .read_to_end(&mut bytes)
        .map_err(|_| VERIFICATION_FAILED)?;
    if bytes.len() as u64 != length {
        return Err(VERIFICATION_FAILED);
    }
    Ok(bytes)
}

/// Open the release hook's staged file without following a link. The streaming
/// verifier then enforces the archive ceiling and the seekable-descriptor
/// contract itself.
fn open_regular(path: &Path) -> Result<File, &'static str> {
    let file = OpenOptions::new()
        .read(true)
        .custom_flags(libc::O_NOFOLLOW | libc::O_CLOEXEC)
        .open(path)
        .map_err(|_| VERIFICATION_FAILED)?;
    if !file
        .metadata()
        .map_err(|_| VERIFICATION_FAILED)?
        .file_type()
        .is_file()
    {
        return Err(VERIFICATION_FAILED);
    }
    Ok(file)
}

fn success() -> ExitCode {
    println!("verify_updater_ok");
    ExitCode::SUCCESS
}

fn fail(code: &'static str) -> ExitCode {
    eprintln!("verify_updater_error={code}");
    ExitCode::from(2)
}
