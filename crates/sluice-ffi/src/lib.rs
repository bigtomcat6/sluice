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

use serde::Deserialize;
use sluice_decision::{
    limit_output, translate_error, translate_request, translate_response, Capabilities, CodecError,
    ErrorCode, Protocol, TargetRoute, Usage,
};
use sluice_protocol::cross_request::{
    convert_request, CarryItem, CarryRecord, RequestConversionError, RequestLosses, RequestOptions,
    RequestPhase,
};
use sluice_protocol::snapshot::{RequestSnapshot, SELECTED_REQUEST_MAX_BYTES};
use sluice_protocol::Protocol as ConversationProtocol;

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

/// The conversation request entry bounds the input body and the serialized
/// output independently, each up to 512 MiB. It is not an aggregate and the
/// decision ABI keeps its 32 MiB bound unchanged.
pub const CONVERSATION_MAX_IO_BYTES: usize = SELECTED_REQUEST_MAX_BYTES;

/// Options are a small fixed record. They are bounded independently from the
/// request body and the carry metadata.
const CONVERSATION_MAX_OPTIONS_BYTES: usize = 1024 * 1024;

/// Carry metadata is bounded independently from the request body and output.
/// It may use up to the conversation ceiling itself, but never charges that
/// ceiling against the body or output.
pub const CONVERSATION_MAX_CARRY_BYTES: usize = 512 * 1024 * 1024;

/// Protocol ids are fixed short tokens. Each id is bounded on its own.
const CONVERSATION_MAX_ID_BYTES: usize = 64;

const CONVERSATION_CODE_NONE: u32 = 0;
const CONVERSATION_CODE_UNSUPPORTED_FEATURE: u32 = 1;
const CONVERSATION_CODE_INVALID_TOOL_CALL_ID: u32 = 2;
const CONVERSATION_CODE_MISSING_MAX_TOKENS: u32 = 3;
const CONVERSATION_CODE_INVALID_BODY: u32 = 4;
const CONVERSATION_CODE_TOO_LARGE: u32 = 5;
const CONVERSATION_CODE_CARRY_STATE: u32 = 6;
const CONVERSATION_CODE_STREAM_CHANGED: u32 = 7;

const CONVERSATION_FLAG_HINT_DROPPED: u32 = 1;
const CONVERSATION_FLAG_UNSUPPORTED_FIELD: u32 = 2;

const CONVERSATION_LOSS_THINKING: u32 = 1;
const CONVERSATION_LOSS_THINKING_SIGNATURE: u32 = 2;

fn conversation_loss_bits(losses: RequestLosses) -> u32 {
    let mut bits = 0;
    if losses.thinking {
        bits |= CONVERSATION_LOSS_THINKING;
    }
    if losses.thinking_signature {
        bits |= CONVERSATION_LOSS_THINKING_SIGNATURE;
    }
    bits
}

/// One conversation conversion's result. On status 200 the body pair owns the
/// encoded request. On a non-200 codec outcome the body pair owns an optional
/// fixed diagnostic and the field pair owns an optional safe fixed field name.
/// The caller copies what it needs and frees each non-null pair once.
#[repr(C)]
pub struct SluiceConversationOutput {
    pub data: *mut u8,
    pub len: usize,
    pub field: *mut u8,
    pub field_len: usize,
    pub status: u16,
    pub code: u32,
    pub flags: u32,
    pub losses: u32,
}

impl SluiceConversationOutput {
    fn empty() -> Self {
        Self {
            data: ptr::null_mut(),
            len: 0,
            field: ptr::null_mut(),
            field_len: 0,
            status: 0,
            code: 0,
            flags: 0,
            losses: 0,
        }
    }
}

fn set_conversation_body(out: &mut SluiceConversationOutput, body: Vec<u8>) {
    if body.is_empty() {
        return;
    }
    let boxed = body.into_boxed_slice();
    out.len = boxed.len();
    out.data = Box::into_raw(boxed) as *mut u8;
}

fn set_conversation_field(out: &mut SluiceConversationOutput, field: String) {
    if field.is_empty() {
        return;
    }
    let boxed = field.into_bytes().into_boxed_slice();
    out.field_len = boxed.len();
    out.field = Box::into_raw(boxed) as *mut u8;
}

fn guard_conversation<F>(out: *mut SluiceConversationOutput, body: F) -> u32
where
    F: FnOnce(&mut SluiceConversationOutput) -> u32,
{
    if out.is_null() {
        return STATUS_INVALID_ARGUMENT;
    }
    // SAFETY: the caller passed a writable SluiceConversationOutput pointer.
    unsafe { *out = SluiceConversationOutput::empty() };
    install_panic_hook();
    let inside = INSIDE_FFI.with(|active| active.replace(true));
    let status = match catch_unwind(AssertUnwindSafe(|| body(unsafe { &mut *out }))) {
        Ok(status) => status,
        Err(_) => {
            // SAFETY: same writable pointer; discard any partially written pairs.
            unsafe {
                if !(*out).data.is_null() {
                    let len = (*out).len;
                    drop(Box::from_raw(std::ptr::slice_from_raw_parts_mut(
                        (*out).data,
                        len,
                    )));
                }
                if !(*out).field.is_null() {
                    let len = (*out).field_len;
                    drop(Box::from_raw(std::ptr::slice_from_raw_parts_mut(
                        (*out).field,
                        len,
                    )));
                }
                *out = SluiceConversationOutput::empty();
            }
            STATUS_PANIC
        }
    };
    INSIDE_FFI.with(|active| active.set(inside));
    status
}

/// Validate every borrowed conversation range before any slice is created.
/// Each part is held to its own documented bound; the parts are never summed.
/// The body is additionally held to the caller's effective hard cap.
fn check_conversation_parts(
    lengths: [usize; 5],
    addresses: [usize; 5],
    hard_cap: usize,
) -> Result<(), u32> {
    for (index, &len) in lengths.iter().enumerate() {
        if len != 0 && addresses[index] == 0 {
            return Err(STATUS_INVALID_ARGUMENT);
        }
    }
    if lengths[0] > CONVERSATION_MAX_ID_BYTES || lengths[1] > CONVERSATION_MAX_ID_BYTES {
        return Err(STATUS_TOO_LARGE);
    }
    if lengths[2] > CONVERSATION_MAX_OPTIONS_BYTES {
        return Err(STATUS_TOO_LARGE);
    }
    if lengths[3] > CONVERSATION_MAX_CARRY_BYTES {
        return Err(STATUS_TOO_LARGE);
    }
    if lengths[4] > hard_cap || lengths[4] > CONVERSATION_MAX_IO_BYTES {
        return Err(STATUS_TOO_LARGE);
    }
    Ok(())
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct OptionsJson {
    model: String,
    stream: bool,
    #[serde(default)]
    default_max_tokens: Option<i64>,
    #[serde(default)]
    max_tokens_override: Option<i64>,
    #[serde(default)]
    intent: Option<IntentJson>,
    #[serde(default)]
    allow_max_effort: bool,
    #[serde(default)]
    strict: bool,
    #[serde(default)]
    chat_reasoning_field: String,
    #[serde(default)]
    output_limit: Option<i64>,
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct IntentJson {
    #[serde(default)]
    disabled: bool,
    #[serde(default)]
    budget_tokens: Option<i64>,
    #[serde(default)]
    effort: Option<String>,
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct PhaseJson {
    #[serde(default)]
    set: bool,
    #[serde(default)]
    null: bool,
    #[serde(default)]
    value: Option<String>,
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct ItemJson {
    id: String,
    #[serde(default)]
    summary: String,
    ciphertext: String,
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct CarryJson {
    replacement: String,
    original: String,
    round: String,
    before_call: usize,
    #[serde(default)]
    has_text: bool,
    #[serde(default)]
    sealed: bool,
    #[serde(default)]
    phase: Option<PhaseJson>,
    items: Vec<ItemJson>,
}

fn conversation_error(out: &mut SluiceConversationOutput, error: RequestConversionError) -> u32 {
    out.status = 400;
    match error {
        RequestConversionError::UnsupportedFeature {
            field_shaped,
            field,
            detail,
        } => {
            out.code = CONVERSATION_CODE_UNSUPPORTED_FEATURE;
            if field_shaped {
                out.flags |= CONVERSATION_FLAG_UNSUPPORTED_FIELD;
                if let Some(field) = field {
                    set_conversation_field(out, field);
                }
                set_conversation_body(out, detail.into_bytes());
            }
        }
        RequestConversionError::InvalidToolCallId => {
            out.code = CONVERSATION_CODE_INVALID_TOOL_CALL_ID;
        }
        RequestConversionError::MissingMaxTokens => {
            out.code = CONVERSATION_CODE_MISSING_MAX_TOKENS;
        }
        RequestConversionError::InvalidBody => {
            out.code = CONVERSATION_CODE_INVALID_BODY;
        }
        RequestConversionError::TooLarge => {
            out.code = CONVERSATION_CODE_TOO_LARGE;
        }
        RequestConversionError::CarryState => {
            out.code = CONVERSATION_CODE_CARRY_STATE;
        }
        RequestConversionError::StreamChanged => {
            out.code = CONVERSATION_CODE_STREAM_CHANGED;
        }
    }
    STATUS_OK
}

/// Decode, adjust, restore and encode one conversation request in a single
/// call. This symbol is additive: it does not change the decision ABI version,
/// layout or bounds.
///
/// # Safety
/// Every pointer/length pair must describe a readable range for this call, and
/// `out` must be null or point to a writable [`SluiceConversationOutput`].
#[no_mangle]
pub unsafe extern "C" fn sluice_conversation_request_v1(
    source_id: *const u8,
    source_id_len: usize,
    target_id: *const u8,
    target_id_len: usize,
    options_json: *const u8,
    options_json_len: usize,
    carry_json: *const u8,
    carry_json_len: usize,
    body: *const u8,
    body_len: usize,
    hard_cap: usize,
    out: *mut SluiceConversationOutput,
) -> u32 {
    guard_conversation(out, |out| {
        if hard_cap == 0 || hard_cap > CONVERSATION_MAX_IO_BYTES {
            return STATUS_INVALID_ARGUMENT;
        }
        let addresses = [
            source_id as usize,
            target_id as usize,
            options_json as usize,
            carry_json as usize,
            body as usize,
        ];
        let lengths = [
            source_id_len,
            target_id_len,
            options_json_len,
            carry_json_len,
            body_len,
        ];
        if let Err(status) = check_conversation_parts(lengths, addresses, hard_cap) {
            return status;
        }
        let (source, target, options_bytes, carry_bytes, body) = unsafe {
            (
                text(source_id as usize, source_id_len),
                text(target_id as usize, target_id_len),
                bytes(options_json as usize, options_json_len),
                bytes(carry_json as usize, carry_json_len),
                bytes(body as usize, body_len),
            )
        };
        let (source, target) = match (source, target) {
            (Ok(source), Ok(target)) => (source, target),
            _ => return STATUS_INVALID_ARGUMENT,
        };
        let (source, target) = match (
            ConversationProtocol::from_id(source),
            ConversationProtocol::from_id(target),
        ) {
            (Some(source), Some(target)) => (source, target),
            _ => return STATUS_INVALID_ARGUMENT,
        };
        let options: OptionsJson = match serde_json::from_slice(options_bytes) {
            Ok(options) => options,
            Err(_) => return STATUS_INVALID_ARGUMENT,
        };
        let carry: Vec<CarryJson> = if carry_bytes.is_empty() {
            Vec::new()
        } else {
            match serde_json::from_slice(carry_bytes) {
                Ok(carry) => carry,
                Err(_) => return STATUS_INVALID_ARGUMENT,
            }
        };
        let (snapshot, parsed_stream) =
            match RequestSnapshot::parse_selected(body, source, hard_cap) {
                Ok((snapshot, _, parsed_stream)) => (snapshot, parsed_stream),
                Err(_) => {
                    out.status = 400;
                    out.code = CONVERSATION_CODE_INVALID_BODY;
                    return STATUS_OK;
                }
            };
        let intent = options.intent.as_ref().map(|intent| {
            if intent.disabled {
                sluice_protocol::cross_request::RequestReasoning::Disabled
            } else if let Some(budget) = intent.budget_tokens {
                sluice_protocol::cross_request::RequestReasoning::Budget(budget)
            } else if let Some(effort) = &intent.effort {
                sluice_protocol::cross_request::RequestReasoning::Effort(effort.clone())
            } else {
                sluice_protocol::cross_request::RequestReasoning::Adaptive
            }
        });
        let mut carry_records = Vec::with_capacity(carry.len());
        for record in &carry {
            let phase = match &record.phase {
                None => None,
                Some(phase) if !phase.set => None,
                Some(phase) if phase.null => Some(RequestPhase::Null),
                Some(phase) => match &phase.value {
                    Some(value) => Some(RequestPhase::Value(value.clone())),
                    None => return STATUS_INVALID_ARGUMENT,
                },
            };
            carry_records.push(CarryRecord {
                replacement: record.replacement.clone(),
                original: record.original.clone(),
                round: record.round.clone(),
                before_call: record.before_call,
                has_text: record.has_text,
                sealed: record.sealed,
                phase,
                items: record
                    .items
                    .iter()
                    .map(|item| CarryItem {
                        id: item.id.clone(),
                        summary: item.summary.clone(),
                        ciphertext: item.ciphertext.clone(),
                    })
                    .collect(),
            });
        }
        let request_options = RequestOptions {
            model: &options.model,
            stream: options.stream,
            body_stream: parsed_stream,
            default_max_tokens: options.default_max_tokens,
            max_tokens_override: options.max_tokens_override,
            intent,
            allow_max_effort: options.allow_max_effort,
            strict: options.strict,
            chat_reasoning_field: &options.chat_reasoning_field,
            output_limit: options.output_limit,
            hard_cap,
            carry: &carry_records,
        };
        match convert_request(source, target, &snapshot, &request_options) {
            Ok(converted) => {
                out.status = 200;
                out.code = CONVERSATION_CODE_NONE;
                if converted.dropped_hints {
                    out.flags |= CONVERSATION_FLAG_HINT_DROPPED;
                }
                out.losses = conversation_loss_bits(converted.losses);
                set_conversation_body(out, converted.body);
                STATUS_OK
            }
            Err(failure) => {
                // A restore failure carries no completed losses; a later
                // bound/encode failure keeps them.
                out.losses = conversation_loss_bits(failure.restore_losses);
                conversation_error(out, failure.error)
            }
        }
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
    fn conversation_parts_are_bounded_independently_not_summed() {
        let addresses = [1usize; 5];
        // Each part sits at its own bound even though the sum is far above the
        // 512 MiB ceiling; no aggregate limit exists.
        let lengths = [8, 12, CONVERSATION_MAX_OPTIONS_BYTES, 400 << 20, 400 << 20];
        // SAFETY: addresses are dummy non-null values; the checker only reads
        // the supplied lengths and never dereferences them.
        let ok = check_conversation_parts(lengths, addresses, CONVERSATION_MAX_IO_BYTES);
        assert_eq!(ok, Ok(()));
        // SAFETY: same dummy ranges; each case exceeds exactly one bound.
        let shared = |options: usize, carry: usize, body: usize, cap: usize| {
            check_conversation_parts([8, 12, options, carry, body], addresses, cap)
        };
        assert_eq!(
            shared(
                CONVERSATION_MAX_OPTIONS_BYTES + 1,
                1,
                1,
                CONVERSATION_MAX_IO_BYTES
            ),
            Err(STATUS_TOO_LARGE)
        );
        assert_eq!(
            shared(
                1,
                CONVERSATION_MAX_CARRY_BYTES + 1,
                1,
                CONVERSATION_MAX_IO_BYTES
            ),
            Err(STATUS_TOO_LARGE)
        );
        assert_eq!(
            shared(1, 1, 1, 0),
            Err(STATUS_TOO_LARGE),
            "the body is bounded by the effective hard cap"
        );
        assert_eq!(
            shared(1, 1, CONVERSATION_MAX_IO_BYTES, CONVERSATION_MAX_IO_BYTES),
            Ok(())
        );
    }

    #[test]
    fn selected_snapshot_allows_a_typed_refusal_past_512_fields() {
        use std::fmt::Write as _;

        let mut body = String::from(
            r#"{"model":"a","messages":[{"role":"user","content":"x"}],"max_output_tokens":1"#,
        );
        for i in 0..510 {
            write!(&mut body, ",\"unused_{i}\":0").unwrap();
        }
        body.push('}');
        let options = br#"{"model":"wire","stream":false,"strict":true,"chat_reasoning_field":""}"#;
        let source = b"openai-chat";
        let target = b"openai-responses";
        let mut out = SluiceConversationOutput::empty();
        // SAFETY: each nonempty input range and the output are live for the call.
        let status = unsafe {
            sluice_conversation_request_v1(
                source.as_ptr(),
                source.len(),
                target.as_ptr(),
                target.len(),
                options.as_ptr(),
                options.len(),
                ptr::null(),
                0,
                body.as_ptr(),
                body.len(),
                body.len(),
                &mut out,
            )
        };
        let result = (out.status, out.code, out.flags);
        // SAFETY: the output was initialized by the call above.
        unsafe {
            sluice_ffi_buffer_free(out.data, out.len);
            sluice_ffi_buffer_free(out.field, out.field_len);
        }
        assert_eq!(status, STATUS_OK);
        assert_eq!(
            result,
            (
                400,
                CONVERSATION_CODE_UNSUPPORTED_FEATURE,
                CONVERSATION_FLAG_UNSUPPORTED_FIELD
            )
        );
    }

    #[test]
    fn conversation_rejects_null_output_and_invalid_bounds() {
        let body = br#"{"model":"a","messages":[{"role":"user","content":"x"}]}"#;
        let options = br#"{"model":"wire","stream":false,"strict":true,"chat_reasoning_field":""}"#;
        let source = b"openai-chat";
        let target = b"anthropic-messages";
        let mut out = SluiceConversationOutput::empty();
        // SAFETY: the test supplies a deliberately null output pointer.
        let status = unsafe {
            sluice_conversation_request_v1(
                source.as_ptr(),
                source.len(),
                target.as_ptr(),
                target.len(),
                options.as_ptr(),
                options.len(),
                ptr::null(),
                0,
                body.as_ptr(),
                body.len(),
                1 << 20,
                ptr::null_mut(),
            )
        };
        assert_eq!(status, STATUS_INVALID_ARGUMENT);
        // SAFETY: valid inputs and a writable output struct.
        let status = unsafe {
            sluice_conversation_request_v1(
                source.as_ptr(),
                source.len(),
                target.as_ptr(),
                target.len(),
                options.as_ptr(),
                options.len(),
                ptr::null(),
                0,
                body.as_ptr(),
                body.len(),
                CONVERSATION_MAX_IO_BYTES + 1,
                &mut out,
            )
        };
        assert_eq!(status, STATUS_INVALID_ARGUMENT);
    }

    #[cfg(feature = "alloc-counter")]
    #[test]
    fn released_conversation_output_leaves_no_live_allocation() {
        let body = br#"{"model":"a","messages":[{"role":"user","content":"x"}]}"#;
        let options = br#"{"model":"wire","stream":false,"strict":true,"chat_reasoning_field":""}"#;
        let source = b"openai-chat";
        let target = b"openai-responses";
        let mut out = SluiceConversationOutput::empty();
        for _ in 0..2 {
            // SAFETY: all pointers are valid static byte arrays.
            let status = unsafe {
                sluice_conversation_request_v1(
                    source.as_ptr(),
                    source.len(),
                    target.as_ptr(),
                    target.len(),
                    options.as_ptr(),
                    options.len(),
                    ptr::null(),
                    0,
                    body.as_ptr(),
                    body.len(),
                    1 << 20,
                    &mut out,
                )
            };
            assert_eq!(status, STATUS_OK);
            assert_eq!(out.status, 200);
            // SAFETY: `out` carries the exact boxed slice from the call above.
            unsafe {
                sluice_ffi_buffer_free(out.data, out.len);
                sluice_ffi_buffer_free(out.field, out.field_len);
            }
            out = SluiceConversationOutput::empty();
        }
        let baseline = alloc_counter::sluice_ffi_alloc_current();
        // SAFETY: same valid static inputs.
        let status = unsafe {
            sluice_conversation_request_v1(
                source.as_ptr(),
                source.len(),
                target.as_ptr(),
                target.len(),
                options.as_ptr(),
                options.len(),
                ptr::null(),
                0,
                body.as_ptr(),
                body.len(),
                1 << 20,
                &mut out,
            )
        };
        assert_eq!(status, STATUS_OK);
        assert_eq!(out.status, 200);
        // SAFETY: `out` carries the exact boxed slice from the call above.
        unsafe {
            sluice_ffi_buffer_free(out.data, out.len);
            sluice_ffi_buffer_free(out.field, out.field_len);
        }
        assert_eq!(alloc_counter::sluice_ffi_alloc_current(), baseline);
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
