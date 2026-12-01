//! Static GUI pins are acquired before exchange. Startup uses only the current
//! process and the pins from the locked durable record, never a disk probe.

use super::super::bundle::{CODE_REQUIREMENT, GUI_PATH};
use serde::{Deserialize, Serialize};
use std::{
    ffi::{c_void, CStr, OsStr},
    os::unix::ffi::OsStrExt,
    path::{Path, PathBuf},
    ptr::{self, NonNull},
};

/// Apple's 20-byte CodeDirectory hash, not the Go Core or archive digest.
#[derive(Clone, Copy, Debug, Eq, PartialEq, Serialize, Deserialize)]
#[serde(transparent)]
pub(crate) struct GuiCdHash([u8; 20]);

impl GuiCdHash {
    pub(crate) fn from_bytes(bytes: [u8; 20]) -> Option<Self> {
        (bytes != [0; 20]).then_some(Self(bytes))
    }

    pub(super) fn is_valid(self) -> bool {
        Self::from_bytes(self.0).is_some()
    }

    fn requirement_text(self) -> String {
        let hex: String = self.0.iter().map(|byte| format!("{byte:02x}")).collect();
        format!("({CODE_REQUIREMENT}) and cdhash H\"{hex}\"")
    }
}

pub(crate) fn kernel_executable() -> Option<PathBuf> {
    let mut buffer = [0u8; libc::PROC_PIDPATHINFO_MAXSIZE as usize];
    let length = unsafe {
        libc::proc_pidpath(
            libc::getpid(),
            buffer.as_mut_ptr().cast(),
            buffer.len() as u32,
        )
    };
    if length <= 0 || length as usize >= buffer.len() {
        return None;
    }
    let bytes = CStr::from_bytes_until_nul(&buffer).ok()?.to_bytes();
    if bytes.len() != length as usize && bytes.len() + 1 != length as usize {
        return None;
    }
    let path = Path::new(OsStr::from_bytes(bytes));
    path.is_absolute().then(|| path.to_path_buf())
}

fn self_code() -> Option<OwnedCf> {
    let mut code = ptr::null();
    let status = unsafe { SecCodeCopySelf(0, &mut code) };
    OwnedCf::checked(status, code)
}

fn dynamic_matches(code: &OwnedCf, pin: Option<GuiCdHash>) -> bool {
    let requirement = match pin {
        Some(pin) => compile_requirement(&pin.requirement_text()),
        None => compile_requirement(CODE_REQUIREMENT),
    };
    requirement.is_some_and(|requirement| unsafe {
        SecCodeCheckValidity(code.as_ptr(), NO_NETWORK_ACCESS, requirement.as_ptr()) == 0
    })
}

/// Do not canonicalize the kernel path: after exchange, following a path on
/// disk can resolve to an object other than the running vnode.
fn exact_gui(executable: &Path, bundle: &Path) -> bool {
    executable.as_os_str() == bundle.join(GUI_PATH).as_os_str()
}

pub(crate) fn running_matches(bundle: &Path, pin: GuiCdHash) -> bool {
    kernel_executable().is_some_and(|path| exact_gui(&path, bundle))
        && self_code().is_some_and(|code| dynamic_matches(&code, Some(pin)))
        && kernel_executable().is_some_and(|path| exact_gui(&path, bundle))
}

#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub(super) enum RunningMatch {
    Target,
    Old,
    OtherSigned,
    Unverified,
    WrongPath,
    Unavailable,
}

pub(super) fn prove_running(bundle: &Path, old: GuiCdHash, target: GuiCdHash) -> RunningMatch {
    let (Some(executable), Some(code)) = (kernel_executable(), self_code()) else {
        return RunningMatch::Unavailable;
    };
    let outcome = classify(&executable, bundle, old, target, |pin| {
        dynamic_matches(&code, pin)
    });
    if kernel_executable().is_some_and(|after| after.as_os_str() == executable.as_os_str()) {
        outcome
    } else {
        RunningMatch::Unavailable
    }
}

pub(super) fn classify(
    executable: &Path,
    bundle: &Path,
    old: GuiCdHash,
    target: GuiCdHash,
    matches: impl Fn(Option<GuiCdHash>) -> bool,
) -> RunningMatch {
    let at_install = exact_gui(executable, bundle);
    if at_install && matches(Some(target)) {
        RunningMatch::Target
    } else if matches(Some(old)) {
        RunningMatch::Old
    } else if !at_install {
        RunningMatch::WrongPath
    } else if matches(None) {
        RunningMatch::OtherSigned
    } else {
        RunningMatch::Unverified
    }
}

/// The bundle verifier already bound CFBundleExecutable to GUI_PATH and
/// authenticated the tree. Recheck Apple's requirement on the same static
/// object used to obtain its CDHash. Never call this for startup evidence.
pub(crate) fn static_gui_cdhash(bundle: &Path) -> Option<GuiCdHash> {
    let path = bundle.as_os_str().as_bytes();
    // All returned objects are owned by this call or borrowed from the live
    // dictionary, and every borrowed buffer is copied before it is released.
    unsafe {
        let url = OwnedCf::new(CFURLCreateFromFileSystemRepresentation(
            ptr::null(),
            path.as_ptr(),
            path.len().try_into().ok()?,
            1,
        ))?;
        let mut code = ptr::null();
        let status = SecStaticCodeCreateWithPath(url.as_ptr(), 0, &mut code);
        let code = OwnedCf::checked(status, code)?;
        let mut info = ptr::null();
        let status = SecCodeCopySigningInformation(code.as_ptr(), 0, &mut info);
        let info = OwnedCf::checked(status, info)?;
        let hash = CFDictionaryGetValue(info.as_ptr(), kSecCodeInfoUnique);
        if hash.is_null() || CFGetTypeID(hash) != CFDataGetTypeID() || CFDataGetLength(hash) != 20 {
            return None;
        }
        let bytes = NonNull::new(CFDataGetBytePtr(hash).cast_mut())?;
        let pin = GuiCdHash::from_bytes(bytes.cast::<[u8; 20]>().as_ptr().read())?;

        // Validate the exact value just read, not merely the signer. A partial
        // signing-info result is not trusted without this validation.
        let requirement = compile_requirement(&pin.requirement_text())?;
        (SecStaticCodeCheckValidity(
            code.as_ptr(),
            STRICT_VALIDATE | NO_NETWORK_ACCESS,
            requirement.as_ptr(),
        ) == 0)
            .then_some(pin)
    }
}

fn compile_requirement(text: &str) -> Option<OwnedCf> {
    const CF_STRING_ENCODING_UTF8: u32 = 0x0800_0100;
    unsafe {
        let text = OwnedCf::new(CFStringCreateWithBytes(
            ptr::null(),
            text.as_ptr(),
            text.len().try_into().ok()?,
            CF_STRING_ENCODING_UTF8,
            0,
        ))?;
        let mut requirement = ptr::null();
        let status = SecRequirementCreateWithString(text.as_ptr(), 0, &mut requirement);
        OwnedCf::checked(status, requirement)
    }
}

type CfRef = *const c_void;

struct OwnedCf(NonNull<c_void>);

impl OwnedCf {
    fn new(raw: CfRef) -> Option<Self> {
        NonNull::new(raw.cast_mut()).map(Self)
    }

    fn as_ptr(&self) -> CfRef {
        self.0.as_ptr()
    }

    fn checked(status: i32, raw: CfRef) -> Option<Self> {
        if status != 0 {
            return None;
        }
        Self::new(raw)
    }
}

impl Drop for OwnedCf {
    fn drop(&mut self) {
        unsafe { CFRelease(self.as_ptr()) };
    }
}

// kSecCSStrictValidate (SecStaticCode.h) and kSecCSNoNetworkAccess (CSCommon.h).
const STRICT_VALIDATE: u32 = 1 << 4;
const NO_NETWORK_ACCESS: u32 = 1 << 29;

// Public API subset from the SDK's SecCode, SecStaticCode, SecRequirement and
// CoreFoundation headers.
#[link(name = "Security", kind = "framework")]
extern "C" {
    static kSecCodeInfoUnique: CfRef;
    fn SecCodeCopySelf(flags: u32, out: *mut CfRef) -> i32;
    fn SecCodeCheckValidity(code: CfRef, flags: u32, requirement: CfRef) -> i32;
    fn SecStaticCodeCreateWithPath(url: CfRef, flags: u32, out: *mut CfRef) -> i32;
    fn SecCodeCopySigningInformation(code: CfRef, flags: u32, out: *mut CfRef) -> i32;
    fn SecRequirementCreateWithString(text: CfRef, flags: u32, out: *mut CfRef) -> i32;
    fn SecStaticCodeCheckValidity(code: CfRef, flags: u32, requirement: CfRef) -> i32;
}

#[link(name = "CoreFoundation", kind = "framework")]
extern "C" {
    fn CFURLCreateFromFileSystemRepresentation(
        allocator: CfRef,
        path: *const u8,
        len: isize,
        directory: u8,
    ) -> CfRef;
    fn CFStringCreateWithBytes(
        allocator: CfRef,
        bytes: *const u8,
        len: isize,
        encoding: u32,
        external: u8,
    ) -> CfRef;
    fn CFDictionaryGetValue(dictionary: CfRef, key: CfRef) -> CfRef;
    fn CFGetTypeID(value: CfRef) -> usize;
    fn CFDataGetTypeID() -> usize;
    fn CFDataGetLength(data: CfRef) -> isize;
    fn CFDataGetBytePtr(data: CfRef) -> *const u8;
    fn CFRelease(value: CfRef);
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn stock_api_rejects_the_fixture_process_against_the_exact_developer_id_requirement() {
        let exe = kernel_executable().expect("kernel reported the fixture executable");
        assert_eq!(
            exe,
            std::env::current_exe().unwrap().canonicalize().unwrap()
        );
        let pin = GuiCdHash::from_bytes([0x11; 20]).unwrap();
        assert!(compile_requirement(&pin.requirement_text()).is_some());
        assert!(!dynamic_matches(&self_code().unwrap(), Some(pin)));
    }
}
