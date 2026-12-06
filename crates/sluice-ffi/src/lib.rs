//! C ABI for the Sluice decision codecs.
//!
//! The crate is a static library linked into the Go Core through one cgo
//! package. It exposes no Rust types across the boundary: every call takes
//! borrowed bytes, writes one fixed C struct, and returns a fixed status. Each
//! export catches a panic and returns a fixed status, so an unwind never crosses
//! FFI and the next call is unaffected.
//!
//! Memory ownership: Rust allocates one output body for a successful call. The
//! caller copies it and then invokes [`sluice_ffi_buffer_free`] with the exact
//! pointer and length from that struct. The same call clears the struct first.
//! Inputs are never retained.
//!
//! Bounds: the sum of all input slices and the serialized output are each
//! limited to 32 MiB. Lengths are validated before any slice is created, and
//! the writer charges every serialized byte to the output budget.

#![deny(unsafe_op_in_unsafe_fn)]

use std::cell::Cell;
use std::panic::{self, catch_unwind, AssertUnwindSafe, PanicHookInfo};
use std::ptr;
use std::slice;
use std::sync::{Once, OnceLock};

use sluice_decision::{
    limit_output, translate_error, translate_request, translate_response, Capabilities, CodecError,
    ErrorCode, Protocol, TargetRoute, Usage,
};

/// Incremented only for an incompatible C layout or semantic change.
pub const ABI_VERSION: u32 = 1;

/// Aggregate input and returned output bound.
pub const MAX_IO_BYTES: usize = 32 * 1024 * 1024;

/// FFI transport statuses. A codec outcome is reported in `SluiceOutput.status`
/// and `SluiceOutput.code` while the function itself returns `STATUS_OK`.
pub const STATUS_OK: u32 = 0;
pub const STATUS_INVALID_ARGUMENT: u32 = 1;
pub const STATUS_TOO_LARGE: u32 = 2;
pub const STATUS_PANIC: u32 = 3;

const CAP_IMAGES: u32 = 1;
const CAP_STRUCTURED: u32 = 2;
const CAP_BOXES: u32 = 4;
const CAP_EXACT_MODEL: u32 = 8;
const CAPABILITIES_MASK: u32 = CAP_IMAGES | CAP_STRUCTURED | CAP_BOXES | CAP_EXACT_MODEL;

const FLAG_DANGER_ZONE_IMAGES: u32 = 1;

/// One call's result. `status` and `code` describe the client-visible codec
/// outcome. On a successful outcome `data`/`len` own the returned body; on an
/// error outcome they own an optional UTF-8 diagnostic sentence (question,
/// field and limit or constraint, never a request value or vendor text).
/// Either way the caller copies what it needs and frees the pair once.
#[repr(C)]
pub struct SluiceOutput {
    pub data: *mut u8,
    pub len: usize,
    pub status: u16,
    pub code: u32,
    pub upstream_status: u16,
    pub flags: u32,
    pub usage_present: u32,
    pub input_tokens: i64,
    pub output_tokens: i64,
    pub total_tokens: i64,
    pub cached_tokens: i64,
    pub cache_write_tokens: i64,
    pub reasoning_tokens: i64,
}

impl SluiceOutput {
    fn empty() -> Self {
        Self {
            data: ptr::null_mut(),
            len: 0,
            status: 0,
            code: 0,
            upstream_status: 0,
            flags: 0,
            usage_present: 0,
            input_tokens: -1,
            output_tokens: -1,
            total_tokens: -1,
            cached_tokens: -1,
            cache_write_tokens: -1,
            reasoning_tokens: -1,
        }
    }
}

fn error_code(code: ErrorCode) -> u32 {
    match code {
        ErrorCode::InvalidJson => 1,
        ErrorCode::InvalidBody => 2,
        ErrorCode::UnsupportedFeature => 3,
        ErrorCode::UpstreamFailed => 4,
        ErrorCode::ContentBlocked => 5,
        ErrorCode::UpstreamRejected => 6,
    }
}

fn set_codec_error(out: &mut SluiceOutput, error: CodecError) {
    let CodecError {
        status,
        code,
        diagnostic,
    } = error;
    out.status = status;
    out.code = error_code(code);
    // Reuse the existing data/len pair instead of growing the C struct. An old
    // caller already frees this pair unconditionally and ignores it on an error,
    // so the layout and ABI version stay compatible.
    if let Some(diagnostic) = diagnostic {
        set_body(out, diagnostic.into_bytes());
    }
}

fn counter(value: Option<u64>) -> i64 {
    value
        .and_then(|value| i64::try_from(value).ok())
        .unwrap_or(-1)
}

fn set_usage(out: &mut SluiceOutput, usage: Option<&Usage>) {
    let Some(usage) = usage else {
        return;
    };
    out.usage_present = 1;
    out.input_tokens = counter(usage.input_tokens);
    out.output_tokens = counter(usage.output_tokens);
    out.total_tokens = counter(usage.total_tokens);
    out.cached_tokens = counter(usage.cached_tokens);
    out.cache_write_tokens = counter(usage.cache_write_tokens);
    out.reasoning_tokens = counter(usage.reasoning_tokens);
}

fn set_body(out: &mut SluiceOutput, body: Vec<u8>) {
    let boxed = body.into_boxed_slice();
    out.len = boxed.len();
    out.data = Box::into_raw(boxed) as *mut u8;
}

/// Validate every borrowed range before any slice is created. The status is
/// deliberately fixed; an invalid pointer is never described.
unsafe fn check_parts(parts: &[(usize, usize)]) -> Result<usize, u32> {
    let mut total = 0usize;
    for &(address, len) in parts {
        if len > MAX_IO_BYTES {
            return Err(STATUS_TOO_LARGE);
        }
        if len != 0 && address == 0 {
            return Err(STATUS_INVALID_ARGUMENT);
        }
        total = total.checked_add(len).ok_or(STATUS_TOO_LARGE)?;
        if total > MAX_IO_BYTES {
            return Err(STATUS_TOO_LARGE);
        }
    }
    Ok(total)
}

/// Borrow one already-validated range. The lifetime is tied to the call.
unsafe fn bytes<'a>(address: usize, len: usize) -> &'a [u8] {
    if len == 0 {
        return &[];
    }
    // SAFETY: check_parts proved a non-null pointer and a bounded length; the
    // caller guarantees the range stays valid for the duration of this call.
    unsafe { slice::from_raw_parts(address as *const u8, len) }
}

unsafe fn text<'a>(address: usize, len: usize) -> Result<&'a str, u32> {
    std::str::from_utf8(unsafe { bytes(address, len) }).map_err(|_| STATUS_INVALID_ARGUMENT)
}

fn protocol(name: &str) -> Result<Protocol, u32> {
    Protocol::from_id(name).ok_or(STATUS_INVALID_ARGUMENT)
}

fn capabilities(bits: u32) -> Result<Capabilities, u32> {
    if bits & !CAPABILITIES_MASK != 0 {
        return Err(STATUS_INVALID_ARGUMENT);
    }
    Ok(Capabilities {
        images: bits & CAP_IMAGES != 0,
        structured: bits & CAP_STRUCTURED != 0,
        boxes: bits & CAP_BOXES != 0,
        exact_model: bits & CAP_EXACT_MODEL != 0,
    })
}

thread_local! {
    static INSIDE_FFI: Cell<bool> = const { Cell::new(false) };
}

fn install_panic_hook() {
    type Hook = Box<dyn Fn(&PanicHookInfo<'_>) + Send + Sync>;
    static PREVIOUS: OnceLock<Hook> = OnceLock::new();
    static INSTALL: Once = Once::new();
    INSTALL.call_once(|| {
        PREVIOUS.get_or_init(panic::take_hook);
        // Rust calls the hook before catching an unwind. Silence only this
        // boundary's panics, without changing other threads' panic handling.
        panic::set_hook(Box::new(|info| {
            if INSIDE_FFI.try_with(Cell::get).unwrap_or(false) {
                return;
            }
            if let Some(previous) = PREVIOUS.get() {
                previous(info);
            }
        }));
    });
}

/// Isolate one export: clear the output, run the body, and turn any unwind into
/// a fixed status. The panic payload is never inspected or formatted.
fn guard<F>(out: *mut SluiceOutput, body: F) -> u32
where
    F: FnOnce(&mut SluiceOutput) -> u32,
{
    if out.is_null() {
        return STATUS_INVALID_ARGUMENT;
    }
    // SAFETY: the caller passed a writable SluiceOutput pointer.
    unsafe { *out = SluiceOutput::empty() };
    install_panic_hook();
    let inside = INSIDE_FFI.with(|active| active.replace(true));
    let status = match catch_unwind(AssertUnwindSafe(|| body(unsafe { &mut *out }))) {
        Ok(status) => status,
        Err(_) => {
            // SAFETY: same writable pointer; discard any partially written body.
            unsafe {
                if !(*out).data.is_null() {
                    let len = (*out).len;
                    drop(Box::from_raw(std::ptr::slice_from_raw_parts_mut(
                        (*out).data,
                        len,
                    )));
                }
                *out = SluiceOutput::empty();
            }
            STATUS_PANIC
        }
    };
    INSIDE_FFI.with(|active| active.set(inside));
    status
}

/// Current C ABI version.
#[no_mangle]
pub extern "C" fn sluice_ffi_abi_version() -> u32 {
    ABI_VERSION
}

/// Free one body returned by an export. A null pointer is a no-op.
///
/// # Safety
/// `data`/`len` must be exactly the pair written by this library and must be
/// freed once.
#[no_mangle]
pub unsafe extern "C" fn sluice_ffi_buffer_free(data: *mut u8, len: usize) {
    if data.is_null() {
        return;
    }
    // SAFETY: the caller contract supplies one boxed slice of exactly len bytes.
    unsafe {
        drop(Box::from_raw(std::ptr::slice_from_raw_parts_mut(data, len)));
    }
}

/// Translate one client decision request for the selected target.
///
/// # Safety
/// Every pointer/length pair must describe a readable range for this call.
#[no_mangle]
pub unsafe extern "C" fn sluice_decision_translate_request(
    source_id: *const u8,
    source_id_len: usize,
    target_id: *const u8,
    target_id_len: usize,
    model: *const u8,
    model_len: usize,
    source_body: *const u8,
    source_body_len: usize,
    capability_bits: u32,
    out: *mut SluiceOutput,
) -> u32 {
    guard(out, |out| {
        let parts = [
            (source_id as usize, source_id_len),
            (target_id as usize, target_id_len),
            (model as usize, model_len),
            (source_body as usize, source_body_len),
        ];
        if let Err(status) = unsafe { check_parts(&parts) } {
            return status;
        }
        let (source, target, model, body) = unsafe {
            (
                text(source_id as usize, source_id_len),
                text(target_id as usize, target_id_len),
                text(model as usize, model_len),
                bytes(source_body as usize, source_body_len),
            )
        };
        let (source, target, model) = match (source, target, model) {
            (Ok(source), Ok(target), Ok(model)) => (source, target, model),
            _ => return STATUS_INVALID_ARGUMENT,
        };
        let (source, target) = match (protocol(source), protocol(target)) {
            (Ok(source), Ok(target)) => (source, target),
            _ => return STATUS_INVALID_ARGUMENT,
        };
        let capabilities = match capabilities(capability_bits) {
            Ok(capabilities) => capabilities,
            Err(status) => return status,
        };
        let route = TargetRoute {
            protocol: target,
            model,
            capabilities,
        };
        let budget = limit_output(MAX_IO_BYTES);
        let translated = translate_request(source, body, &route);
        if budget.exceeded() {
            return STATUS_TOO_LARGE;
        }
        match translated {
            Ok(translated) => {
                out.status = 200;
                if translated.danger_zone_images {
                    out.flags |= FLAG_DANGER_ZONE_IMAGES;
                }
                set_body(out, translated.body);
                STATUS_OK
            }
            Err(error) => {
                set_codec_error(out, error);
                STATUS_OK
            }
        }
    })
}

/// Translate one complete upstream 2xx decision response for the client.
///
/// # Safety
/// Every pointer/length pair must describe a readable range for this call.
#[no_mangle]
pub unsafe extern "C" fn sluice_decision_translate_response(
    upstream_id: *const u8,
    upstream_id_len: usize,
    client_id: *const u8,
    client_id_len: usize,
    model: *const u8,
    model_len: usize,
    client_body: *const u8,
    client_body_len: usize,
    upstream_body: *const u8,
    upstream_body_len: usize,
    capability_bits: u32,
    out: *mut SluiceOutput,
) -> u32 {
    guard(out, |out| {
        let parts = [
            (upstream_id as usize, upstream_id_len),
            (client_id as usize, client_id_len),
            (model as usize, model_len),
            (client_body as usize, client_body_len),
            (upstream_body as usize, upstream_body_len),
        ];
        if let Err(status) = unsafe { check_parts(&parts) } {
            return status;
        }
        let (upstream, client, model, client_body, upstream_body) = unsafe {
            (
                text(upstream_id as usize, upstream_id_len),
                text(client_id as usize, client_id_len),
                text(model as usize, model_len),
                bytes(client_body as usize, client_body_len),
                bytes(upstream_body as usize, upstream_body_len),
            )
        };
        let (upstream, client, model) = match (upstream, client, model) {
            (Ok(upstream), Ok(client), Ok(model)) => (upstream, client, model),
            _ => return STATUS_INVALID_ARGUMENT,
        };
        let (upstream, client) = match (protocol(upstream), protocol(client)) {
            (Ok(upstream), Ok(client)) => (upstream, client),
            _ => return STATUS_INVALID_ARGUMENT,
        };
        let capabilities = match capabilities(capability_bits) {
            Ok(capabilities) => capabilities,
            Err(status) => return status,
        };
        let route = TargetRoute {
            protocol: upstream,
            model,
            capabilities,
        };
        let budget = limit_output(MAX_IO_BYTES);
        let translated = translate_response(upstream, upstream_body, client, client_body, &route);
        if budget.exceeded() {
            return STATUS_TOO_LARGE;
        }
        match translated {
            Ok(translated) => {
                out.status = 200;
                set_body(out, translated.body);
                set_usage(out, translated.usage.as_ref());
                STATUS_OK
            }
            Err(error) => {
                set_codec_error(out, error);
                STATUS_OK
            }
        }
    })
}

/// Classify a non-2xx upstream decision reply.
///
/// # Safety
/// The id/body pointer pairs must describe readable ranges for this call.
#[no_mangle]
pub unsafe extern "C" fn sluice_decision_translate_error(
    upstream_id: *const u8,
    upstream_id_len: usize,
    client_id: *const u8,
    client_id_len: usize,
    upstream_status: u16,
    upstream_body: *const u8,
    upstream_body_len: usize,
    out: *mut SluiceOutput,
) -> u32 {
    guard(out, |out| {
        let parts = [
            (upstream_id as usize, upstream_id_len),
            (client_id as usize, client_id_len),
            (upstream_body as usize, upstream_body_len),
        ];
        if let Err(status) = unsafe { check_parts(&parts) } {
            return status;
        }
        let (upstream, client, body) = unsafe {
            (
                text(upstream_id as usize, upstream_id_len),
                text(client_id as usize, client_id_len),
                bytes(upstream_body as usize, upstream_body_len),
            )
        };
        let (upstream, client) = match (upstream, client) {
            (Ok(upstream), Ok(client)) => (upstream, client),
            _ => return STATUS_INVALID_ARGUMENT,
        };
        let (upstream, client) = match (protocol(upstream), protocol(client)) {
            (Ok(upstream), Ok(client)) => (upstream, client),
            _ => return STATUS_INVALID_ARGUMENT,
        };
        let classified = translate_error(upstream, client, upstream_status, body);
        out.status = classified.status;
        out.code = error_code(classified.code);
        out.upstream_status = classified.status;
        STATUS_OK
    })
}

#[cfg(feature = "alloc-counter")]
mod alloc_counter {
    use std::alloc::{GlobalAlloc, Layout, System};
    use std::sync::atomic::{AtomicI64, AtomicU64, Ordering};

    static CURRENT: AtomicI64 = AtomicI64::new(0);
    static TOTAL: AtomicU64 = AtomicU64::new(0);
    static PEAK: AtomicU64 = AtomicU64::new(0);

    struct Counting;

    // SAFETY: delegates every operation to the system allocator and only
    // records sizes with atomics.
    unsafe impl GlobalAlloc for Counting {
        unsafe fn alloc(&self, layout: Layout) -> *mut u8 {
            let pointer = unsafe { System.alloc(layout) };
            if !pointer.is_null() {
                let current = CURRENT.fetch_add(layout.size() as i64, Ordering::Relaxed)
                    + layout.size() as i64;
                if current > 0 {
                    PEAK.fetch_max(current as u64, Ordering::Relaxed);
                }
                TOTAL.fetch_add(layout.size() as u64, Ordering::Relaxed);
            }
            pointer
        }

        unsafe fn dealloc(&self, pointer: *mut u8, layout: Layout) {
            unsafe { System.dealloc(pointer, layout) };
            CURRENT.fetch_sub(layout.size() as i64, Ordering::Relaxed);
        }

        unsafe fn realloc(&self, pointer: *mut u8, layout: Layout, new_size: usize) -> *mut u8 {
            let new_pointer = unsafe { System.realloc(pointer, layout, new_size) };
            if !new_pointer.is_null() {
                let delta = new_size as i64 - layout.size() as i64;
                let current = CURRENT.fetch_add(delta, Ordering::Relaxed) + delta;
                if current > 0 {
                    PEAK.fetch_max(current as u64, Ordering::Relaxed);
                }
                if new_size > layout.size() {
                    TOTAL.fetch_add((new_size - layout.size()) as u64, Ordering::Relaxed);
                }
            }
            new_pointer
        }
    }

    #[global_allocator]
    static ALLOCATOR: Counting = Counting;

    #[no_mangle]
    pub extern "C" fn sluice_ffi_alloc_current() -> i64 {
        CURRENT.load(Ordering::Relaxed)
    }

    #[no_mangle]
    pub extern "C" fn sluice_ffi_alloc_total() -> u64 {
        TOTAL.load(Ordering::Relaxed)
    }

    #[no_mangle]
    pub extern "C" fn sluice_ffi_alloc_peak() -> u64 {
        PEAK.load(Ordering::Relaxed)
    }
}

/// Exercise the production panic guard and its cleanup from the linked Go test.
///
/// # Safety
/// `out` must be null or point to a writable `SluiceOutput`.
#[cfg(feature = "alloc-counter")]
#[no_mangle]
pub unsafe extern "C" fn sluice_ffi_test_panic(out: *mut SluiceOutput) -> u32 {
    guard(out, |out| {
        out.status = 200;
        set_body(out, vec![42]);
        panic!("synthetic private decision payload");
    })
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn panic_is_sanitized_and_the_next_call_succeeds() {
        let mut out = SluiceOutput::empty();
        let status = guard(&mut out, |_| panic!("payload must stay private"));
        assert_eq!(status, STATUS_PANIC);
        assert_eq!(out.status, 0);
        assert!(out.data.is_null());
        let status = guard(&mut out, |out| {
            out.status = 200;
            STATUS_OK
        });
        assert_eq!(status, STATUS_OK);
        assert_eq!(out.status, 200);
    }

    #[test]
    fn invalid_pointer_is_rejected_before_a_slice_exists() {
        let mut out = SluiceOutput::empty();
        // SAFETY: the test supplies deliberately invalid arguments and a
        // writable output struct; no slice is created for the null input.
        let status = unsafe {
            sluice_decision_translate_request(
                ptr::null(),
                0,
                b"openai-decisions".as_ptr(),
                b"openai-decisions".len(),
                b"m".as_ptr(),
                1,
                ptr::null(),
                0,
                0,
                &mut out,
            )
        };
        assert_eq!(status, STATUS_INVALID_ARGUMENT);
    }

    #[test]
    fn abi_version_is_stable() {
        assert_eq!(sluice_ffi_abi_version(), ABI_VERSION);
    }

    #[cfg(feature = "alloc-counter")]
    #[test]
    fn released_output_leaves_no_live_allocation() {
        let request = br#"{"model":"build","state":"x","questions":{"q":{"type":"noul","instructions":"?"}}}"#;
        let source = b"system-one";
        let target = b"openai-decisions";
        let model = b"gpt-6-luna";
        let mut out = SluiceOutput::empty();
        // Warm the thread-local budget and any lazy standard-library state with
        // one complete call, then measure the next call and its release.
        for _ in 0..2 {
            // SAFETY: all pointers are valid static byte arrays.
            let status = unsafe {
                sluice_decision_translate_request(
                    source.as_ptr(),
                    source.len(),
                    target.as_ptr(),
                    target.len(),
                    model.as_ptr(),
                    model.len(),
                    request.as_ptr(),
                    request.len(),
                    0,
                    &mut out,
                )
            };
            assert_eq!(status, STATUS_OK);
            assert_eq!(out.status, 200);
            // SAFETY: `out` carries the exact boxed slice from the call above.
            unsafe { sluice_ffi_buffer_free(out.data, out.len) };
            out = SluiceOutput::empty();
        }
        let baseline = alloc_counter::sluice_ffi_alloc_current();
        // SAFETY: all pointers are valid static byte arrays.
        let status = unsafe {
            sluice_decision_translate_request(
                source.as_ptr(),
                source.len(),
                target.as_ptr(),
                target.len(),
                model.as_ptr(),
                model.len(),
                request.as_ptr(),
                request.len(),
                0,
                &mut out,
            )
        };
        assert_eq!(status, STATUS_OK);
        assert_eq!(out.status, 200);
        // SAFETY: `out` carries the exact boxed slice from the call above.
        unsafe { sluice_ffi_buffer_free(out.data, out.len) };
        assert_eq!(alloc_counter::sluice_ffi_alloc_current(), baseline);
    }
}
