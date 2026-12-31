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
use sluice_protocol::cross_events::{
    DecodeOutcome, DecodedFrameFacts, DecodedPayload, EncodeStep, EventBlockKind, EventCodecError,
    EventCodecIssue, EventEditMask, EventEdits, EventFinish, EventRecord, EventStream, EventUsage,
    EVENT_DETAIL_EDIT, EVENT_DETAIL_VERSION, EVENT_STREAM_MAX_CHUNK_BYTES,
    EVENT_STREAM_MAX_FRAME_RECORDS, EVENT_STREAM_MAX_STEP_BYTES,
};
use sluice_protocol::cross_request::{
    convert_request_legacy, convert_request_with_alias_restore_losses, CarryItem, CarryRecord,
    RequestConversionError, RequestConversionFailure, RequestLoss, RequestLosses, RequestOptions,
    RequestPhase,
};
use sluice_protocol::cross_stream::chat_response_events::{ChatCodecError, ChatResponseCodec};
use sluice_protocol::response_events::InputTransformation;
use sluice_protocol::response_events::RESPONSE_EVENT_MAX_BODY_BYTES;
use sluice_protocol::snapshot::{RequestSnapshot, SELECTED_REQUEST_MAX_BYTES};
use sluice_protocol::tool_names::ToolNameMap;
use sluice_protocol::FailureOrigin;
use sluice_protocol::Protocol as ConversationProtocol;

#[doc(hidden)]
pub mod chat_response_events_codec;
#[doc(hidden)]
pub mod failure_codec;
#[doc(hidden)]
pub mod response_events_codec;
#[doc(hidden)]
pub mod tool_names_codec;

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

/// The additive v2 conversation result. The first eight members are the v1
/// layout; the trailing names pair and exact loss counts never change the v1
/// struct. A content outcome still uses `status`/`code` exactly like v1; an
/// empty alias table has count 0 and a null pair, and a zero loss count means
/// that category did not occur.
#[repr(C)]
pub struct SluiceConversationOutputV2 {
    pub data: *mut u8,
    pub len: usize,
    pub field: *mut u8,
    pub field_len: usize,
    pub status: u16,
    pub code: u32,
    pub flags: u32,
    pub losses: u32,
    pub names: *mut u8,
    pub names_len: usize,
    pub names_count: u32,
    pub reserved: u32,
    /// Exact occurrence counts for the fixed request-loss categories. The v1
    /// struct and symbols never carried these; a zero count is absent.
    pub thinking_losses: u32,
    pub thinking_signature_losses: u32,
    pub hint_field_losses: u32,
    pub cache_control_losses: u32,
    pub tool_error_losses: u32,
    pub compaction_losses: u32,
    pub prompt_cache_options_losses: u32,
    pub prompt_cache_retention_losses: u32,
}

impl SluiceConversationOutputV2 {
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
            names: ptr::null_mut(),
            names_len: 0,
            names_count: 0,
            reserved: 0,
            thinking_losses: 0,
            thinking_signature_losses: 0,
            hint_field_losses: 0,
            cache_control_losses: 0,
            tool_error_losses: 0,
            compaction_losses: 0,
            prompt_cache_options_losses: 0,
            prompt_cache_retention_losses: 0,
        }
    }
}

fn set_conversation_body(out: &mut SluiceConversationOutputV2, body: Vec<u8>) {
    if body.is_empty() {
        return;
    }
    let boxed = body.into_boxed_slice();
    out.len = boxed.len();
    out.data = Box::into_raw(boxed) as *mut u8;
}

fn set_conversation_field(out: &mut SluiceConversationOutputV2, field: String) {
    if field.is_empty() {
        return;
    }
    let boxed = field.into_bytes().into_boxed_slice();
    out.field_len = boxed.len();
    out.field = Box::into_raw(boxed) as *mut u8;
}

/// Publish the alias table only after it encoded completely. A table over the
/// fixed `TOOL_NAMES_MAX_BYTES` or entry-count bound returns `STATUS_TOO_LARGE`
/// without writing any output pair; the caller maps it to the typed
/// conversation `TOO_LARGE` outcome before publishing a successful body.
fn set_conversation_names(
    out: &mut SluiceConversationOutputV2,
    names: &ToolNameMap,
) -> Result<(), u32> {
    if names.is_empty() {
        return Ok(());
    }
    let count = u32::try_from(names.len()).map_err(|_| STATUS_TOO_LARGE)?;
    let encoded = tool_names_codec::encode(names)?;
    let boxed = encoded.into_boxed_slice();
    out.names_len = boxed.len();
    out.names = Box::into_raw(boxed) as *mut u8;
    out.names_count = count;
    Ok(())
}

fn set_conversation_loss_counts(out: &mut SluiceConversationOutputV2, losses: &RequestLosses) {
    let count = |loss: RequestLoss| -> u32 { losses.count(loss) };
    out.thinking_losses = count(RequestLoss::Thinking);
    out.thinking_signature_losses = count(RequestLoss::ThinkingSignature);
    out.hint_field_losses = count(RequestLoss::HintField);
    out.cache_control_losses = count(RequestLoss::CacheControl);
    out.tool_error_losses = count(RequestLoss::ToolError);
    out.compaction_losses = count(RequestLoss::Compaction);
    out.prompt_cache_options_losses = count(RequestLoss::PromptCacheOptions);
    out.prompt_cache_retention_losses = count(RequestLoss::PromptCacheRetention);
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

fn guard_conversation_v2<F>(out: *mut SluiceConversationOutputV2, body: F) -> u32
where
    F: FnOnce(&mut SluiceConversationOutputV2) -> u32,
{
    if out.is_null() {
        return STATUS_INVALID_ARGUMENT;
    }
    // SAFETY: the caller passed a writable SluiceConversationOutputV2 pointer.
    unsafe { *out = SluiceConversationOutputV2::empty() };
    install_panic_hook();
    let inside = INSIDE_FFI.with(|active| active.replace(true));
    let status = match catch_unwind(AssertUnwindSafe(|| body(unsafe { &mut *out }))) {
        Ok(status) => status,
        Err(_) => {
            // SAFETY: same writable pointer; discard every partially written pair.
            unsafe {
                for (pointer, length) in [
                    ((*out).data, (*out).len),
                    ((*out).field, (*out).field_len),
                    ((*out).names, (*out).names_len),
                ] {
                    if !pointer.is_null() {
                        drop(Box::from_raw(std::ptr::slice_from_raw_parts_mut(
                            pointer, length,
                        )));
                    }
                }
                *out = SluiceConversationOutputV2::empty();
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

fn conversation_error(out: &mut SluiceConversationOutputV2, error: RequestConversionError) -> u32 {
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
/// layout or bounds. The v1 export keeps the pre-v2 spelling for long ordinary
/// Messages tool names and never emits an alias table.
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
        let mut full = SluiceConversationOutputV2::empty();
        let status = unsafe {
            conversation_request_inner(
                source_id,
                source_id_len,
                target_id,
                target_id_len,
                options_json,
                options_json_len,
                carry_json,
                carry_json_len,
                body,
                body_len,
                hard_cap,
                &mut full,
                false,
            )
        };
        // The v1 layout never carries a names pair; an inactive request leaves
        // it empty. Copy only the stable prefix.
        out.data = full.data;
        out.len = full.len;
        out.field = full.field;
        out.field_len = full.field_len;
        out.status = full.status;
        out.code = full.code;
        out.flags = full.flags;
        out.losses = full.losses;
        status
    })
}

/// Decode, adjust, restore and encode one conversation request and return the
/// exact attempt-local alias table, including plain aliases generated for long
/// ordinary Messages tool names. This symbol is additive; the v1 layout and
/// symbol above stay unchanged and are still the ordinary call.
///
/// # Safety
/// Every pointer/length pair must describe a readable range for this call, and
/// `out` must be null or point to a writable [`SluiceConversationOutputV2`] that
/// overlaps no input range. Inputs are borrowed only for this synchronous call.
#[no_mangle]
pub unsafe extern "C" fn sluice_conversation_request_v2(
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
    out: *mut SluiceConversationOutputV2,
) -> u32 {
    guard_conversation_v2(out, |out| unsafe {
        conversation_request_inner(
            source_id,
            source_id_len,
            target_id,
            target_id_len,
            options_json,
            options_json_len,
            carry_json,
            carry_json_len,
            body,
            body_len,
            hard_cap,
            out,
            true,
        )
    })
}

/// Shared body for the v1 and v2 conversation request exports. The v1 caller
/// passes `want_names = false`: it keeps the pre-v2 Messages tool-name spelling
/// and discards the alias table. The v2 caller passes `true` to receive the
/// generated plain aliases with their table.
#[allow(clippy::too_many_arguments)]
unsafe fn conversation_request_inner(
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
    out: &mut SluiceConversationOutputV2,
    want_names: bool,
) -> u32 {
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
    let (snapshot, parsed_stream) = match RequestSnapshot::parse_selected(body, source, hard_cap) {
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
    let converted = if want_names {
        convert_request_with_alias_restore_losses(source, target, &snapshot, &request_options)
            .and_then(|(converted, restore_losses)| {
                // Bound and publish the exact attempt-local table before the
                // body. A table failure keeps restore losses, not encoder losses.
                set_conversation_names(out, &converted.tool_names).map_err(|_| {
                    RequestConversionFailure {
                        error: RequestConversionError::TooLarge,
                        restore_losses,
                    }
                })?;
                Ok(converted)
            })
    } else {
        // v1 keeps the pre-v2 behavior: generated plain aliases belong only to
        // the additive v2 export that can also return their map.
        convert_request_legacy(source, target, &snapshot, &request_options)
    };
    match converted {
        Ok(converted) => {
            out.status = 200;
            out.code = CONVERSATION_CODE_NONE;
            if converted.dropped_hints {
                out.flags |= CONVERSATION_FLAG_HINT_DROPPED;
            }
            out.losses = conversation_loss_bits(converted.losses);
            set_conversation_loss_counts(out, &converted.losses);
            set_conversation_body(out, converted.body);
            STATUS_OK
        }
        Err(failure) => {
            // A restore failure carries no completed losses; a later
            // bound/encode failure keeps them.
            out.losses = conversation_loss_bits(failure.restore_losses);
            set_conversation_loss_counts(out, &failure.restore_losses);
            conversation_error(out, failure.error)
        }
    }
}
// ---------------------------------------------------------------------------
// Bounded typed failure evidence (ordinary non-stream rejection support)
// ---------------------------------------------------------------------------
//
// This ABI is additive. It does not change the decision codec layout, the
// conversation request schema, or ABI_VERSION. The projection carries only the
// finite typed evidence the existing Go failure reader consumes; it carries no
// health scope, penalty, fallback, cooldown or configured-provider rule.

/// One bounded error-unit projection. `message` and `usage` own independent
/// optional byte pairs; every non-null pair is freed once with
/// `sluice_ffi_buffer_free`. Flags are fixed [`failure_codec::FLAG_*`] bits.
/// `FLAG_INSUFFICIENT_CREDITS_SHAPE` is payload-only: the caller keeps its
/// official-provider, actual-status and veto/quota gates.
#[repr(C)]
pub struct SluiceFailureOutput {
    pub message: *mut u8,
    pub message_len: usize,
    pub usage: *mut u8,
    pub usage_len: usize,
    pub failure_class: u8,
    pub evidence: u8,
    pub unknown_field: u8,
    pub unknown_location: u8,
    pub chat_status_candidate: u16,
    pub flags: u32,
    pub message_index: u64,
    pub reserved: u32,
}

impl SluiceFailureOutput {
    fn empty() -> Self {
        Self {
            message: ptr::null_mut(),
            message_len: 0,
            usage: ptr::null_mut(),
            usage_len: 0,
            failure_class: 0,
            evidence: 0,
            unknown_field: 0,
            unknown_location: 0,
            chat_status_candidate: 0,
            flags: 0,
            message_index: 0,
            reserved: 0,
        }
    }
}

fn set_failure_pair(pointer: &mut *mut u8, length: &mut usize, body: Vec<u8>) {
    if body.is_empty() {
        return;
    }
    let boxed = body.into_boxed_slice();
    *length = boxed.len();
    *pointer = Box::into_raw(boxed) as *mut u8;
}

fn guard_failure<F>(out: *mut SluiceFailureOutput, body: F) -> u32
where
    F: FnOnce(&mut SluiceFailureOutput) -> u32,
{
    if out.is_null() {
        return STATUS_INVALID_ARGUMENT;
    }
    // SAFETY: the caller passed a writable struct of this exact layout.
    unsafe { *out = SluiceFailureOutput::empty() };
    install_panic_hook();
    let inside = INSIDE_FFI.with(|active| active.replace(true));
    let status = match catch_unwind(AssertUnwindSafe(|| body(unsafe { &mut *out }))) {
        Ok(status) => status,
        Err(_) => {
            // SAFETY: same writable pointer; discard any partially written pairs.
            unsafe {
                if !(*out).message.is_null() {
                    let len = (*out).message_len;
                    drop(Box::from_raw(std::ptr::slice_from_raw_parts_mut(
                        (*out).message,
                        len,
                    )));
                }
                if !(*out).usage.is_null() {
                    let len = (*out).usage_len;
                    drop(Box::from_raw(std::ptr::slice_from_raw_parts_mut(
                        (*out).usage,
                        len,
                    )));
                }
                *out = SluiceFailureOutput::empty();
            }
            STATUS_PANIC
        }
    };
    INSIDE_FFI.with(|active| active.set(inside));
    status
}

/// Byte-format version of the fixed failure-evidence projection. Startup
/// compares it independently from the decision ABI and every other codec.
#[no_mangle]
pub extern "C" fn sluice_failure_evidence_format_v1() -> u32 {
    failure_codec::FAILURE_EVIDENCE_FORMAT_VERSION
}

/// Project one complete bounded error unit into fixed typed failure evidence.
///
/// # Safety
/// The protocol and body pointer pairs must describe readable ranges for this
/// call, and `out` must be null or point to a writable [`SluiceFailureOutput`].
#[no_mangle]
pub unsafe extern "C" fn sluice_failure_project_v1(
    protocol_id: *const u8,
    protocol_id_len: usize,
    origin_kind: u32,
    upstream_status: u16,
    event_kind: u32,
    provisional: u32,
    body: *const u8,
    body_len: usize,
    out: *mut SluiceFailureOutput,
) -> u32 {
    guard_failure(out, |out| {
        if origin_kind > failure_codec::ORIGIN_MAX
            || event_kind > failure_codec::EVENT_MAX
            || provisional > 1
        {
            return STATUS_INVALID_ARGUMENT;
        }
        if protocol_id_len > failure_codec::MAX_ID_BYTES || body_len > failure_codec::MAX_UNIT_BYTES
        {
            return STATUS_TOO_LARGE;
        }
        if (protocol_id_len != 0 && protocol_id.is_null()) || (body_len != 0 && body.is_null()) {
            return STATUS_INVALID_ARGUMENT;
        }
        let protocol = match unsafe { text(protocol_id as usize, protocol_id_len) } {
            Ok(protocol) => protocol,
            Err(status) => return status,
        };
        let protocol = match ConversationProtocol::from_id(protocol) {
            Some(protocol) => protocol,
            None => return STATUS_INVALID_ARGUMENT,
        };
        let origin = match origin_kind {
            failure_codec::ORIGIN_HTTP_RESPONSE => FailureOrigin::HttpResponse,
            failure_codec::ORIGIN_SUCCESS_BODY => FailureOrigin::SuccessBody,
            failure_codec::ORIGIN_STREAM_FRAME => FailureOrigin::StreamFrame,
            _ => return STATUS_INVALID_ARGUMENT,
        };
        let event = match event_kind {
            failure_codec::EVENT_NONE => None,
            failure_codec::EVENT_ERROR => Some("error"),
            failure_codec::EVENT_RESPONSE_FAILED => Some("response.failed"),
            _ => return STATUS_INVALID_ARGUMENT,
        };
        let body = unsafe { bytes(body as usize, body_len) };
        let projection = match failure_codec::project(
            protocol,
            origin,
            upstream_status,
            event,
            provisional == 1,
            body,
        ) {
            Ok(projection) => projection,
            Err(sluice_protocol::error_map::error_evidence::ErrorUnitError::TooLarge) => {
                return STATUS_TOO_LARGE;
            }
        };
        out.failure_class = projection.class;
        out.evidence = projection.evidence;
        out.flags = projection.flags;
        out.chat_status_candidate = projection.chat_status_candidate;
        out.unknown_field = projection.unknown_field;
        out.unknown_location = projection.unknown_location;
        out.message_index = projection.message_index;
        if let Some(message) = projection.message {
            set_failure_pair(&mut out.message, &mut out.message_len, message);
        }
        if let Some(usage) = projection.usage {
            set_failure_pair(&mut out.usage, &mut out.usage_len, usage);
        }
        STATUS_OK
    })
}

// ---------------------------------------------------------------------------
// F2b coupled event codec (inactive pilot)
// ---------------------------------------------------------------------------
//
// This ABI is additive. It does not change the decision codec layout, the
// conversation request schema, or ABI_VERSION. The stream handle is
// single-owner; the caller must close it exactly once.

/// Version of the byte format used for decoded records and materialized
/// records, and of the encode-step envelope. It is independent of the request
/// codec schema and of the decision C ABI version.
///
/// Version 3 adds the bounded Responses phase and finite input-transformation
/// sections after the terminal sealed-reasoning records. Version 2 readers must
/// reject it instead of reading the phase count as reserved.
pub const EVENT_CODEC_FORMAT_VERSION: u32 = 3;

const EVENT_MAX_ID_BYTES: usize = 64;
const EVENT_MAX_MODEL_BYTES: usize = 8 * 1024;
const EVENT_MAX_RECORDS_BLOB_BYTES: usize = 8 * 1024 * 1024;
const EVENT_RECORDS_HEADER_BYTES: usize = 32;
const EVENT_RECORD_BYTES: usize = 112;
const EVENT_FACTS_BYTES: usize = 64;
const EVENT_TERMINAL_BYTES: usize = 32;
const EVENT_MAX_TERMINAL_RECORDS: usize = 4096;
const EVENT_PHASE_BYTES: usize = 32;
const EVENT_MAX_PHASE_RECORDS: usize = 4096;
const EVENT_MAX_TRANSFORMATIONS: usize = 4096;

/// One edit envelope: 48-byte fixed header plus the selected UTF-8 values.
/// It shares the record-envelope format version.
const EVENT_EDIT_HEADER_BYTES: usize = 48;
const EVENT_MAX_EDIT_BYTES: usize = EVENT_MAX_RECORDS_BLOB_BYTES;
const EVENT_EDIT_PRESENCE_TEXT: u16 = 1;
const EVENT_EDIT_PRESENCE_SIGNATURE: u16 = 2;
const EVENT_EDIT_PRESENCE_ID: u16 = 4;
const EVENT_EDIT_PRESENCE_NAME: u16 = 8;
const EVENT_EDIT_PRESENCE_STOP: u16 = 16;
const EVENT_EDIT_PRESENCE_MASK: u16 = EVENT_EDIT_PRESENCE_TEXT
    | EVENT_EDIT_PRESENCE_SIGNATURE
    | EVENT_EDIT_PRESENCE_ID
    | EVENT_EDIT_PRESENCE_NAME
    | EVENT_EDIT_PRESENCE_STOP;

pub const EVENT_DECODE_FRAME: u16 = 1;
pub const EVENT_DECODE_NEED_INPUT: u16 = 2;
pub const EVENT_DECODE_END: u16 = 3;

const EVENT_FLAG_SOURCE_TERMINAL: u32 = 1;

const EVENT_ENCODE_SEMANTIC: u32 = 1;
const EVENT_ENCODE_TERMINAL: u32 = 2;

const EVENT_CODE_MALFORMED: u32 = 1;
const EVENT_CODE_TRUNCATED: u32 = 2;
const EVENT_CODE_UNSUPPORTED_SOURCE: u32 = 3;
const EVENT_CODE_UNREPRESENTABLE: u32 = 4;
const EVENT_CODE_ORDER: u32 = 5;
const EVENT_CODE_STATE: u32 = 6;
const EVENT_CODE_BACKPRESSURE: u32 = 7;
const EVENT_CODE_TOO_LARGE: u32 = 8;
const EVENT_CODE_UPSTREAM_FAILED: u32 = 9;

const EVENT_PRESENCE_TEXT: u16 = 1;
const EVENT_PRESENCE_SIGNATURE: u16 = 2;
const EVENT_PRESENCE_ID: u16 = 4;
const EVENT_PRESENCE_NAME: u16 = 8;
const EVENT_PRESENCE_STOP: u16 = 16;
const EVENT_PRESENCE_INPUT: u16 = 32;
const EVENT_PRESENCE_OUTPUT: u16 = 64;
const EVENT_PRESENCE_CACHED_READ: u16 = 128;
const EVENT_PRESENCE_CACHE_WRITE: u16 = 256;
const EVENT_PRESENCE_REASONING: u16 = 512;
const EVENT_STRING_PRESENCE: u16 = EVENT_PRESENCE_TEXT
    | EVENT_PRESENCE_SIGNATURE
    | EVENT_PRESENCE_ID
    | EVENT_PRESENCE_NAME
    | EVENT_PRESENCE_STOP;
const EVENT_USAGE_PRESENCE: u16 = EVENT_PRESENCE_INPUT
    | EVENT_PRESENCE_OUTPUT
    | EVENT_PRESENCE_CACHED_READ
    | EVENT_PRESENCE_CACHE_WRITE
    | EVENT_PRESENCE_REASONING;

const EVENT_FACT_MODEL: u16 = 1;
const EVENT_FACT_USAGE: u16 = 2;
const EVENT_FACT_ANSWER_BRANCH: u16 = 4;
const EVENT_FACT_DROPPED_TOOL: u16 = 8;
const EVENT_FACT_RECOVERED: u16 = 16;

const EVENT_USAGE_FLAG_INPUT: u8 = 1;
const EVENT_USAGE_FLAG_CACHED_READ: u8 = 2;
const EVENT_USAGE_FLAG_OUTPUT: u8 = 4;
const EVENT_USAGE_FLAG_REASONING: u8 = 8;

const EVENT_PROTOCOL_OPENAI_CHAT: u8 = 1;
const EVENT_PROTOCOL_OPENAI_RESPONSES: u8 = 2;
const EVENT_PROTOCOL_ANTHROPIC_MESSAGES: u8 = 3;
const EVENT_PROTOCOL_GEMINI: u8 = 4;
const EVENT_PROTOCOL_OLLAMA: u8 = 5;

const EVENT_TAG_START: u8 = 1;
const EVENT_TAG_BLOCK_START: u8 = 2;
const EVENT_TAG_TEXT: u8 = 3;
const EVENT_TAG_THINKING: u8 = 4;
const EVENT_TAG_SIGNATURE: u8 = 5;
const EVENT_TAG_OPAQUE: u8 = 6;
const EVENT_TAG_TOOL_START: u8 = 7;
const EVENT_TAG_TOOL_ARGS: u8 = 8;
const EVENT_TAG_BLOCK_END: u8 = 9;
const EVENT_TAG_USAGE: u8 = 10;
const EVENT_TAG_FINISH: u8 = 11;
const EVENT_TAG_IMAGE: u8 = 12;

/// One single-owner stream handle. The arenas are owned by Rust and are only
/// valid until the next call that writes the same arena, or until the handle is
/// freed. Callers copy any frame or record they retain.
pub struct SluiceEventStream {
    stream: EventStream,
    decode_arena: Vec<u8>,
    encode_arena: Vec<u8>,
}

/// One decode step. `data`/`len` view the handle's decode arena. `code` is zero
/// on success; a non-zero code is a fixed typed error and `state` is zero.
#[repr(C)]
pub struct SluiceEventDecodeOutput {
    pub data: *mut u8,
    pub len: usize,
    pub frame_index: u64,
    pub consumed: usize,
    pub state: u16,
    pub reserved: u16,
    pub code: u32,
    pub detail: u32,
    pub flags: u32,
}

impl SluiceEventDecodeOutput {
    fn empty() -> Self {
        Self {
            data: ptr::null_mut(),
            len: 0,
            frame_index: 0,
            consumed: 0,
            state: 0,
            reserved: 0,
            code: 0,
            detail: 0,
            flags: 0,
        }
    }
}

/// One encode step. `data`/`len` view the handle's encode arena and carry the
/// versioned frame envelope. Flags are meaningful only when `code` is zero.
#[repr(C)]
pub struct SluiceEventEncodeOutput {
    pub data: *mut u8,
    pub len: usize,
    pub flags: u32,
    pub code: u32,
    pub detail: u32,
    pub reserved: u32,
}

impl SluiceEventEncodeOutput {
    fn empty() -> Self {
        Self {
            data: ptr::null_mut(),
            len: 0,
            flags: 0,
            code: 0,
            detail: 0,
            reserved: 0,
        }
    }
}

/// One status-only stream step (`finish_frame`). A non-zero `code` is a fixed
/// typed error and `detail` names its fixed numeric shape.
#[repr(C)]
pub struct SluiceEventFrameStatus {
    pub code: u32,
    pub detail: u32,
    pub reserved: u32,
}

impl SluiceEventFrameStatus {
    fn empty() -> Self {
        Self {
            code: 0,
            detail: 0,
            reserved: 0,
        }
    }
}

fn event_code(issue: EventCodecIssue) -> u32 {
    match issue {
        EventCodecIssue::Malformed => EVENT_CODE_MALFORMED,
        EventCodecIssue::Truncated => EVENT_CODE_TRUNCATED,
        EventCodecIssue::UnsupportedSource => EVENT_CODE_UNSUPPORTED_SOURCE,
        EventCodecIssue::Unrepresentable => EVENT_CODE_UNREPRESENTABLE,
        EventCodecIssue::Order => EVENT_CODE_ORDER,
        EventCodecIssue::State => EVENT_CODE_STATE,
        EventCodecIssue::Backpressure => EVENT_CODE_BACKPRESSURE,
        EventCodecIssue::TooLarge => EVENT_CODE_TOO_LARGE,
        EventCodecIssue::UpstreamFailed => EVENT_CODE_UPSTREAM_FAILED,
    }
}

fn set_decode_error(out: &mut SluiceEventDecodeOutput, error: EventCodecError) {
    out.code = event_code(error.issue);
    out.detail = u32::from(error.detail);
}

fn set_encode_error(out: &mut SluiceEventEncodeOutput, error: EventCodecError) {
    out.code = event_code(error.issue);
    out.detail = u32::from(error.detail);
}

fn guard_event_decode<F>(out: *mut SluiceEventDecodeOutput, body: F) -> u32
where
    F: FnOnce(&mut SluiceEventDecodeOutput) -> u32,
{
    if out.is_null() {
        return STATUS_INVALID_ARGUMENT;
    }
    // SAFETY: the caller passed a writable struct of this exact layout.
    unsafe { *out = SluiceEventDecodeOutput::empty() };
    install_panic_hook();
    let inside = INSIDE_FFI.with(|active| active.replace(true));
    let status = match catch_unwind(AssertUnwindSafe(|| body(unsafe { &mut *out }))) {
        Ok(status) => status,
        Err(_) => {
            // SAFETY: same writable pointer. The arenas belong to the handle,
            // so only the view fields need clearing.
            unsafe { *out = SluiceEventDecodeOutput::empty() };
            STATUS_PANIC
        }
    };
    INSIDE_FFI.with(|active| active.set(inside));
    status
}

fn guard_event_encode<F>(out: *mut SluiceEventEncodeOutput, body: F) -> u32
where
    F: FnOnce(&mut SluiceEventEncodeOutput) -> u32,
{
    if out.is_null() {
        return STATUS_INVALID_ARGUMENT;
    }
    // SAFETY: the caller passed a writable struct of this exact layout.
    unsafe { *out = SluiceEventEncodeOutput::empty() };
    install_panic_hook();
    let inside = INSIDE_FFI.with(|active| active.replace(true));
    let status = match catch_unwind(AssertUnwindSafe(|| body(unsafe { &mut *out }))) {
        Ok(status) => status,
        Err(_) => {
            // SAFETY: same writable pointer; arenas stay with the handle.
            unsafe { *out = SluiceEventEncodeOutput::empty() };
            STATUS_PANIC
        }
    };
    INSIDE_FFI.with(|active| active.set(inside));
    status
}

fn guard_event_status<F>(out: *mut SluiceEventFrameStatus, body: F) -> u32
where
    F: FnOnce(&mut SluiceEventFrameStatus) -> u32,
{
    if out.is_null() {
        return STATUS_INVALID_ARGUMENT;
    }
    // SAFETY: the caller passed a writable struct of this exact layout.
    unsafe { *out = SluiceEventFrameStatus::empty() };
    install_panic_hook();
    let inside = INSIDE_FFI.with(|active| active.replace(true));
    let status = match catch_unwind(AssertUnwindSafe(|| body(unsafe { &mut *out }))) {
        Ok(status) => status,
        Err(_) => {
            // SAFETY: same writable pointer.
            unsafe { *out = SluiceEventFrameStatus::empty() };
            STATUS_PANIC
        }
    };
    INSIDE_FFI.with(|active| active.set(inside));
    status
}

fn guard_event_new<F>(out: *mut *mut SluiceEventStream, body: F) -> u32
where
    F: FnOnce() -> Result<*mut SluiceEventStream, u32>,
{
    if out.is_null() {
        return STATUS_INVALID_ARGUMENT;
    }
    // SAFETY: the caller passed a writable handle pointer.
    unsafe { *out = ptr::null_mut() };
    install_panic_hook();
    let inside = INSIDE_FFI.with(|active| active.replace(true));
    let status = match catch_unwind(AssertUnwindSafe(body)) {
        Ok(Ok(handle)) => {
            // SAFETY: same writable pointer.
            unsafe { *out = handle };
            STATUS_OK
        }
        Ok(Err(status)) => status,
        Err(_) => STATUS_PANIC,
    };
    INSIDE_FFI.with(|active| active.set(inside));
    status
}

fn check_event_part(address: usize, len: usize, bound: usize) -> Result<(), u32> {
    if len > bound {
        return Err(STATUS_TOO_LARGE);
    }
    if len != 0 && address == 0 {
        return Err(STATUS_INVALID_ARGUMENT);
    }
    Ok(())
}

fn arena_ptr(arena: &mut Vec<u8>) -> (*mut u8, usize) {
    if arena.is_empty() {
        (ptr::null_mut(), 0)
    } else {
        (arena.as_mut_ptr(), arena.len())
    }
}

fn push_string_field(
    presence: &mut u16,
    bits: u16,
    strings: &mut Vec<u8>,
    fixed: &mut [u8],
    value: Option<&str>,
    offset_slot: usize,
    length_slot: usize,
) -> Result<(), EventCodecError> {
    let (offset, len) = match value {
        Some(value) => {
            *presence |= bits;
            let offset = strings.len();
            strings.extend_from_slice(value.as_bytes());
            (offset, value.len())
        }
        None => (0, 0),
    };
    let offset =
        u32::try_from(offset).map_err(|_| EventCodecError::new(EventCodecIssue::TooLarge, 0))?;
    let len = u32::try_from(len).map_err(|_| EventCodecError::new(EventCodecIssue::TooLarge, 0))?;
    fixed[offset_slot..offset_slot + 4].copy_from_slice(&offset.to_le_bytes());
    fixed[length_slot..length_slot + 4].copy_from_slice(&len.to_le_bytes());
    Ok(())
}

/// Serialize one frame's ordered records into the versioned little-endian
/// record envelope. Offsets are relative to the string section; presence bits
/// distinguish an absent string from an empty one.
fn serialize_records(
    records: &[sluice_protocol::cross_events::IndexedRecord],
    observed_model: Option<&str>,
    facts: &DecodedFrameFacts,
    out: &mut Vec<u8>,
) -> Result<(), EventCodecError> {
    if records.len() > u32::MAX as usize {
        return Err(EventCodecError::new(EventCodecIssue::TooLarge, 0));
    }
    let facts_offset = EVENT_RECORDS_HEADER_BYTES
        .checked_add(records.len().saturating_mul(EVENT_RECORD_BYTES))
        .ok_or_else(|| EventCodecError::new(EventCodecIssue::TooLarge, 0))?;
    out.clear();
    out.extend_from_slice(&EVENT_CODEC_FORMAT_VERSION.to_le_bytes());
    out.extend_from_slice(&(records.len() as u32).to_le_bytes());
    out.extend_from_slice(&0u32.to_le_bytes()); // string_bytes
    out.extend_from_slice(&0u32.to_le_bytes()); // model offset
    out.extend_from_slice(&0u32.to_le_bytes()); // model length
    out.extend_from_slice(&0u32.to_le_bytes()); // facts offset
    out.extend_from_slice(&0u32.to_le_bytes()); // facts length
    out.extend_from_slice(&0u32.to_le_bytes()); // reserved

    let mut strings = Vec::new();
    let mut fixed = Vec::with_capacity(records.len().saturating_mul(EVENT_RECORD_BYTES));
    for indexed in records {
        let mut presence = 0u16;
        let mut finish = 0u8;
        let mut block = 0u64;
        let mut tool_index = 0u64;
        let mut usage = [0u64; 5];
        let mut layout = [0u8; EVENT_RECORD_BYTES];
        let (tag, text, signature, id, name, stop) = match &indexed.record {
            EventRecord::Start => (EVENT_TAG_START, None, None, None, None, None),
            EventRecord::BlockStart {
                block: record_block,
                kind,
            } => {
                block = *record_block;
                layout[1] = kind.tag();
                (EVENT_TAG_BLOCK_START, None, None, None, None, None)
            }
            EventRecord::Text {
                block: record_block,
                text,
                signature,
            } => {
                block = *record_block;
                (
                    EVENT_TAG_TEXT,
                    Some(text.as_str()),
                    signature.as_deref(),
                    None,
                    None,
                    None,
                )
            }
            EventRecord::Thinking {
                block: record_block,
                text,
            } => {
                block = *record_block;
                (
                    EVENT_TAG_THINKING,
                    Some(text.as_str()),
                    None,
                    None,
                    None,
                    None,
                )
            }
            EventRecord::Signature {
                block: record_block,
                signature,
            } => {
                block = *record_block;
                (
                    EVENT_TAG_SIGNATURE,
                    None,
                    Some(signature.as_str()),
                    None,
                    None,
                    None,
                )
            }
            EventRecord::Opaque {
                block: record_block,
                data,
            } => {
                block = *record_block;
                (
                    EVENT_TAG_OPAQUE,
                    Some(data.as_str()),
                    None,
                    None,
                    None,
                    None,
                )
            }
            EventRecord::Image {
                block: record_block,
                media_type,
                data,
                url,
            } => {
                block = *record_block;
                (
                    EVENT_TAG_IMAGE,
                    (!data.is_empty()).then_some(data.as_str()),
                    None,
                    (!url.is_empty()).then_some(url.as_str()),
                    (!media_type.is_empty()).then_some(media_type.as_str()),
                    None,
                )
            }
            EventRecord::ToolStart {
                block: record_block,
                index,
                id,
                name,
                signature,
            } => {
                block = *record_block;
                tool_index = *index;
                (
                    EVENT_TAG_TOOL_START,
                    None,
                    signature.as_deref(),
                    Some(id.as_str()),
                    Some(name.as_str()),
                    None,
                )
            }
            EventRecord::ToolArgs {
                block: record_block,
                index,
                text,
            } => {
                block = *record_block;
                tool_index = *index;
                (
                    EVENT_TAG_TOOL_ARGS,
                    Some(text.as_str()),
                    None,
                    None,
                    None,
                    None,
                )
            }
            EventRecord::BlockEnd {
                block: record_block,
            } => {
                block = *record_block;
                (EVENT_TAG_BLOCK_END, None, None, None, None, None)
            }
            EventRecord::Usage(EventUsage {
                input,
                output,
                cached_read,
                cache_write,
                reasoning,
            }) => {
                if let Some(value) = input {
                    presence |= EVENT_PRESENCE_INPUT;
                    usage[0] = *value;
                }
                if let Some(value) = output {
                    presence |= EVENT_PRESENCE_OUTPUT;
                    usage[1] = *value;
                }
                if let Some(value) = cached_read {
                    presence |= EVENT_PRESENCE_CACHED_READ;
                    usage[2] = *value;
                }
                if let Some(value) = cache_write {
                    presence |= EVENT_PRESENCE_CACHE_WRITE;
                    usage[3] = *value;
                }
                if let Some(value) = reasoning {
                    presence |= EVENT_PRESENCE_REASONING;
                    usage[4] = *value;
                }
                (EVENT_TAG_USAGE, None, None, None, None, None)
            }
            EventRecord::Finish {
                finish: reason,
                stop_sequence,
            } => {
                finish = reason.tag();
                (
                    EVENT_TAG_FINISH,
                    None,
                    None,
                    None,
                    None,
                    stop_sequence.as_deref(),
                )
            }
        };
        layout[0] = tag;
        layout[2] = finish;
        layout[8..16].copy_from_slice(&block.to_le_bytes());
        layout[16..24].copy_from_slice(&indexed.index.to_le_bytes());
        layout[24..32].copy_from_slice(&tool_index.to_le_bytes());
        for (slot, value) in usage.iter().enumerate() {
            let at = 32 + slot * 8;
            layout[at..at + 8].copy_from_slice(&value.to_le_bytes());
        }
        push_string_field(
            &mut presence,
            EVENT_PRESENCE_TEXT,
            &mut strings,
            &mut layout,
            text,
            72,
            76,
        )?;
        push_string_field(
            &mut presence,
            EVENT_PRESENCE_SIGNATURE,
            &mut strings,
            &mut layout,
            signature,
            80,
            84,
        )?;
        push_string_field(
            &mut presence,
            EVENT_PRESENCE_ID,
            &mut strings,
            &mut layout,
            id,
            88,
            92,
        )?;
        push_string_field(
            &mut presence,
            EVENT_PRESENCE_NAME,
            &mut strings,
            &mut layout,
            name,
            96,
            100,
        )?;
        push_string_field(
            &mut presence,
            EVENT_PRESENCE_STOP,
            &mut strings,
            &mut layout,
            stop,
            104,
            108,
        )?;
        layout[4..6].copy_from_slice(&presence.to_le_bytes());
        fixed.extend_from_slice(&layout);
    }
    if fixed.len().saturating_add(EVENT_RECORDS_HEADER_BYTES) > EVENT_MAX_RECORDS_BLOB_BYTES
        || strings.len() > EVENT_MAX_RECORDS_BLOB_BYTES
    {
        return Err(EventCodecError::new(EventCodecIssue::TooLarge, 0));
    }
    let (model_offset, model_len) = match observed_model {
        // An empty observation is a string at the origin with zero length; it
        // must not point past the string section merely because records wrote
        // text first.
        Some(model) if !model.is_empty() => {
            let offset = u32::try_from(strings.len())
                .map_err(|_| EventCodecError::new(EventCodecIssue::TooLarge, 0))?;
            let len = u32::try_from(model.len())
                .map_err(|_| EventCodecError::new(EventCodecIssue::TooLarge, 0))?;
            strings.extend_from_slice(model.as_bytes());
            (offset, len)
        }
        _ => (0, 0),
    };

    let model = facts.model.as_ref();
    let usage = facts.usage.as_ref();
    let mut facts_flags = 0u16;
    if model.is_some() {
        facts_flags |= EVENT_FACT_MODEL;
    }
    if usage.is_some() {
        facts_flags |= EVENT_FACT_USAGE;
    }
    if facts.answer_branch.is_some() {
        facts_flags |= EVENT_FACT_ANSWER_BRANCH;
    }
    if facts.dropped_tool {
        facts_flags |= EVENT_FACT_DROPPED_TOOL;
    }
    if facts.recovered {
        facts_flags |= EVENT_FACT_RECOVERED;
    }

    let mut usage_flags = 0u8;
    let mut usage_counters = [0u64; 4];
    if let Some(usage) = usage {
        let counters = [
            (EVENT_USAGE_FLAG_INPUT, usage.usage.input),
            (EVENT_USAGE_FLAG_CACHED_READ, usage.usage.cached_read),
            (EVENT_USAGE_FLAG_OUTPUT, usage.usage.output),
            (EVENT_USAGE_FLAG_REASONING, usage.usage.reasoning),
        ];
        for (slot, (bit, value)) in counters.into_iter().enumerate() {
            if let Some(value) = value {
                usage_flags |= bit;
                usage_counters[slot] = u64::try_from(value)
                    .map_err(|_| EventCodecError::new(EventCodecIssue::TooLarge, 0))?;
            }
        }
    }

    let mut facts_layout = [0u8; EVENT_FACTS_BYTES];
    facts_layout[0..2].copy_from_slice(&facts_flags.to_le_bytes());
    facts_layout[2] = match facts.payload {
        DecodedPayload::Absent => 0,
        DecodedPayload::Json => 1,
        DecodedPayload::ChatDone => 2,
    };
    facts_layout[3] = model.map_or(0, |model| model.tag());
    facts_layout[4] = usage.map_or(0, |usage| usage.state.tag());
    facts_layout[5] = usage_flags;
    if let Some(branch) = facts.answer_branch {
        facts_layout[8..16].copy_from_slice(&branch.to_le_bytes());
    }
    for (slot, value) in usage_counters.iter().enumerate() {
        let at = 16 + slot * 8;
        facts_layout[at..at + 8].copy_from_slice(&value.to_le_bytes());
    }

    let (fact_model_offset, fact_model_len) = match model.and_then(|model| model.model.as_deref()) {
        Some(model) => push_facts_string(&mut strings, model)?,
        None => (0, 0),
    };
    facts_layout[48..52].copy_from_slice(&fact_model_offset.to_le_bytes());
    facts_layout[52..56].copy_from_slice(&fact_model_len.to_le_bytes());

    if facts.terminal_reasoning.len() > EVENT_MAX_TERMINAL_RECORDS {
        return Err(EventCodecError::new(EventCodecIssue::TooLarge, 0));
    }
    let mut terminal_fixed = Vec::with_capacity(
        facts
            .terminal_reasoning
            .len()
            .saturating_mul(EVENT_TERMINAL_BYTES),
    );
    for item in &facts.terminal_reasoning {
        let (id_offset, id_len) = push_facts_string(&mut strings, &item.id)?;
        let (encrypted_offset, encrypted_len) =
            push_facts_string(&mut strings, &item.encrypted_content)?;
        let mut layout = [0u8; EVENT_TERMINAL_BYTES];
        layout[0..4].copy_from_slice(&id_offset.to_le_bytes());
        layout[4..8].copy_from_slice(&id_len.to_le_bytes());
        layout[8..12].copy_from_slice(&encrypted_offset.to_le_bytes());
        layout[12..16].copy_from_slice(&encrypted_len.to_le_bytes());
        layout[16..24].copy_from_slice(&item.item_index.to_le_bytes());
        layout[24] = protocol_tag(item.origin);
        terminal_fixed.extend_from_slice(&layout);
    }
    let terminal_count = u32::try_from(facts.terminal_reasoning.len())
        .map_err(|_| EventCodecError::new(EventCodecIssue::TooLarge, 0))?;
    facts_layout[56..60].copy_from_slice(&terminal_count.to_le_bytes());

    if facts.phases.len() > EVENT_MAX_PHASE_RECORDS {
        return Err(EventCodecError::new(EventCodecIssue::TooLarge, 0));
    }
    let mut phase_fixed = Vec::with_capacity(facts.phases.len().saturating_mul(EVENT_PHASE_BYTES));
    for item in &facts.phases {
        // An absent member never produces a fact; a fact always carries an
        // explicit null or a string value.
        if !item.phase.present {
            return Err(EventCodecError::new(EventCodecIssue::Malformed, 0));
        }
        let mut layout = [0u8; EVENT_PHASE_BYTES];
        layout[0..8].copy_from_slice(&item.block.to_le_bytes());
        if let Some(before) = item.before {
            layout[8..16].copy_from_slice(&before.to_le_bytes());
            layout[25] = 1;
        }
        layout[24] = if item.phase.null { 1 } else { 2 };
        if !item.phase.null {
            let (value_offset, value_len) = push_facts_string(&mut strings, &item.phase.value)?;
            layout[16..20].copy_from_slice(&value_offset.to_le_bytes());
            layout[20..24].copy_from_slice(&value_len.to_le_bytes());
        }
        phase_fixed.extend_from_slice(&layout);
    }
    let phase_count = u16::try_from(facts.phases.len())
        .map_err(|_| EventCodecError::new(EventCodecIssue::TooLarge, 0))?;
    facts_layout[6..8].copy_from_slice(&phase_count.to_le_bytes());

    if facts.input_transformations.len() > EVENT_MAX_TRANSFORMATIONS {
        return Err(EventCodecError::new(EventCodecIssue::TooLarge, 0));
    }
    let mut transformations = Vec::with_capacity(facts.input_transformations.len());
    for transformation in &facts.input_transformations {
        transformations.push(transformation_tag(*transformation));
    }
    let transformation_count = u32::try_from(facts.input_transformations.len())
        .map_err(|_| EventCodecError::new(EventCodecIssue::TooLarge, 0))?;
    facts_layout[60..64].copy_from_slice(&transformation_count.to_le_bytes());

    if strings.len() > EVENT_MAX_RECORDS_BLOB_BYTES {
        return Err(EventCodecError::new(EventCodecIssue::TooLarge, 0));
    }
    let string_bytes = u32::try_from(strings.len())
        .map_err(|_| EventCodecError::new(EventCodecIssue::TooLarge, 0))?;
    let facts_offset = u32::try_from(facts_offset)
        .map_err(|_| EventCodecError::new(EventCodecIssue::TooLarge, 0))?;
    let facts_len = u32::try_from(
        EVENT_FACTS_BYTES
            .saturating_add(terminal_fixed.len())
            .saturating_add(phase_fixed.len())
            .saturating_add(transformations.len()),
    )
    .map_err(|_| EventCodecError::new(EventCodecIssue::TooLarge, 0))?;
    out[8..12].copy_from_slice(&string_bytes.to_le_bytes());
    out[12..16].copy_from_slice(&model_offset.to_le_bytes());
    out[16..20].copy_from_slice(&model_len.to_le_bytes());
    out[20..24].copy_from_slice(&facts_offset.to_le_bytes());
    out[24..28].copy_from_slice(&facts_len.to_le_bytes());
    out.extend_from_slice(&fixed);
    out.extend_from_slice(&facts_layout);
    out.extend_from_slice(&terminal_fixed);
    out.extend_from_slice(&phase_fixed);
    out.extend_from_slice(&transformations);
    out.extend_from_slice(&strings);
    if out.len() > EVENT_MAX_RECORDS_BLOB_BYTES {
        return Err(EventCodecError::new(EventCodecIssue::TooLarge, 0));
    }
    Ok(())
}

fn transformation_tag(transformation: InputTransformation) -> u8 {
    match transformation {
        InputTransformation::OrganizationMismatch => 1,
        InputTransformation::EndUserMismatch => 2,
        InputTransformation::ModelMismatch => 3,
        InputTransformation::PrefixMismatch => 4,
        InputTransformation::TurnBoundary => 5,
        InputTransformation::Unknown => 6,
    }
}

fn push_facts_string(strings: &mut Vec<u8>, value: &str) -> Result<(u32, u32), EventCodecError> {
    let offset = u32::try_from(strings.len())
        .map_err(|_| EventCodecError::new(EventCodecIssue::TooLarge, 0))?;
    let len = u32::try_from(value.len())
        .map_err(|_| EventCodecError::new(EventCodecIssue::TooLarge, 0))?;
    strings.extend_from_slice(value.as_bytes());
    Ok((offset, len))
}

fn protocol_tag(protocol: ConversationProtocol) -> u8 {
    match protocol {
        ConversationProtocol::OpenAiChat => EVENT_PROTOCOL_OPENAI_CHAT,
        ConversationProtocol::OpenAiResponses => EVENT_PROTOCOL_OPENAI_RESPONSES,
        ConversationProtocol::AnthropicMessages => EVENT_PROTOCOL_ANTHROPIC_MESSAGES,
        ConversationProtocol::Gemini => EVENT_PROTOCOL_GEMINI,
        ConversationProtocol::Ollama => EVENT_PROTOCOL_OLLAMA,
    }
}

fn read_u16(blob: &[u8], offset: usize) -> u16 {
    u16::from_le_bytes([blob[offset], blob[offset + 1]])
}

fn read_u32(blob: &[u8], offset: usize) -> u32 {
    u32::from_le_bytes([
        blob[offset],
        blob[offset + 1],
        blob[offset + 2],
        blob[offset + 3],
    ])
}

fn read_u64(blob: &[u8], offset: usize) -> u64 {
    u64::from_le_bytes([
        blob[offset],
        blob[offset + 1],
        blob[offset + 2],
        blob[offset + 3],
        blob[offset + 4],
        blob[offset + 5],
        blob[offset + 6],
        blob[offset + 7],
    ])
}

fn read_record_string(
    strings: &[u8],
    offset: u32,
    len: u32,
    present: bool,
    copied: &mut usize,
) -> Result<Option<String>, EventCodecError> {
    if !present {
        if offset != 0 || len != 0 {
            return Err(EventCodecError::new(EventCodecIssue::Malformed, 0));
        }
        return Ok(None);
    }
    let start = offset as usize;
    let end = start
        .checked_add(len as usize)
        .ok_or(EventCodecError::new(EventCodecIssue::Malformed, 0))?;
    // Field ranges may overlap in a hostile envelope. Charge every copied byte
    // against the string section so overlapping references cannot multiply the
    // materialized strings beyond the envelope itself.
    *copied = copied
        .checked_add(len as usize)
        .ok_or(EventCodecError::new(EventCodecIssue::Malformed, 0))?;
    if *copied > strings.len() {
        return Err(EventCodecError::new(EventCodecIssue::Malformed, 0));
    }
    let value = strings
        .get(start..end)
        .ok_or(EventCodecError::new(EventCodecIssue::Malformed, 0))?;
    let value = std::str::from_utf8(value)
        .map_err(|_| EventCodecError::new(EventCodecIssue::Malformed, 0))?;
    Ok(Some(value.to_string()))
}

/// Parse one materialized record envelope. `EncodeOne` requires exactly one
/// record, so a different count is rejected before any record field is parsed
/// or copied.
fn parse_records(blob: &[u8]) -> Result<Option<EventRecord>, EventCodecError> {
    if blob.len() < EVENT_RECORDS_HEADER_BYTES {
        return Err(EventCodecError::new(EventCodecIssue::Malformed, 0));
    }
    let version = read_u32(blob, 0);
    if version != EVENT_CODEC_FORMAT_VERSION {
        return Err(EventCodecError::new(
            EventCodecIssue::State,
            EVENT_DETAIL_VERSION,
        ));
    }
    let count = read_u32(blob, 4) as usize;
    if count > EVENT_STREAM_MAX_FRAME_RECORDS {
        return Err(EventCodecError::new(EventCodecIssue::Malformed, 0));
    }
    if count != 1 {
        return Ok(None);
    }
    let string_bytes = read_u32(blob, 8) as usize;
    let model_offset = read_u32(blob, 12);
    let model_len = read_u32(blob, 16);
    let facts_offset = read_u32(blob, 20) as usize;
    let facts_len = read_u32(blob, 24) as usize;
    let reserved = read_u32(blob, 28);
    if reserved != 0 || facts_len != EVENT_FACTS_BYTES {
        return Err(EventCodecError::new(EventCodecIssue::Malformed, 0));
    }
    let fixed_bytes = EVENT_RECORDS_HEADER_BYTES
        .checked_add(EVENT_RECORD_BYTES)
        .ok_or(EventCodecError::new(EventCodecIssue::Malformed, 0))?;
    if facts_offset != fixed_bytes {
        return Err(EventCodecError::new(EventCodecIssue::Malformed, 0));
    }
    let strings_offset = fixed_bytes
        .checked_add(facts_len)
        .ok_or(EventCodecError::new(EventCodecIssue::Malformed, 0))?;
    let expected = strings_offset
        .checked_add(string_bytes)
        .ok_or(EventCodecError::new(EventCodecIssue::Malformed, 0))?;
    if blob.len() != expected {
        return Err(EventCodecError::new(EventCodecIssue::Malformed, 0));
    }
    // A materialized rewrite never carries frame facts or terminal reasoning;
    // require the fixed block to be the all-zero form this writer emits.
    if blob[fixed_bytes..strings_offset]
        .iter()
        .any(|byte| *byte != 0)
    {
        return Err(EventCodecError::new(EventCodecIssue::Malformed, 0));
    }
    let strings = &blob[strings_offset..];
    let mut copied = 0usize;
    let _ = read_record_string(
        strings,
        model_offset,
        model_len,
        model_len != 0,
        &mut copied,
    )?;
    let record = &blob[EVENT_RECORDS_HEADER_BYTES..fixed_bytes];
    let tag = record[0];
    let block_kind = record[1];
    let finish = record[2];
    if record[3] != 0 || read_u16(record, 6) != 0 {
        return Err(EventCodecError::new(EventCodecIssue::Malformed, 0));
    }
    let presence = read_u16(record, 4);
    let block = read_u64(record, 8);
    let tool_index = read_u64(record, 24);
    let usage = [
        read_u64(record, 32),
        read_u64(record, 40),
        read_u64(record, 48),
        read_u64(record, 56),
        read_u64(record, 64),
    ];
    let text = read_record_string(
        strings,
        read_u32(record, 72),
        read_u32(record, 76),
        presence & EVENT_PRESENCE_TEXT != 0,
        &mut copied,
    )?;
    let signature = read_record_string(
        strings,
        read_u32(record, 80),
        read_u32(record, 84),
        presence & EVENT_PRESENCE_SIGNATURE != 0,
        &mut copied,
    )?;
    let id = read_record_string(
        strings,
        read_u32(record, 88),
        read_u32(record, 92),
        presence & EVENT_PRESENCE_ID != 0,
        &mut copied,
    )?;
    let name = read_record_string(
        strings,
        read_u32(record, 96),
        read_u32(record, 100),
        presence & EVENT_PRESENCE_NAME != 0,
        &mut copied,
    )?;
    let stop = read_record_string(
        strings,
        read_u32(record, 104),
        read_u32(record, 108),
        presence & EVENT_PRESENCE_STOP != 0,
        &mut copied,
    )?;
    if presence & !(EVENT_STRING_PRESENCE | EVENT_USAGE_PRESENCE) != 0 {
        return Err(EventCodecError::new(EventCodecIssue::Malformed, 0));
    }
    let no_usage = presence & EVENT_USAGE_PRESENCE == 0;
    let usage_present = presence & EVENT_USAGE_PRESENCE;
    let malformed = || EventCodecError::new(EventCodecIssue::Malformed, 0);
    let record = match tag {
        EVENT_TAG_START if presence == 0 => EventRecord::Start,
        EVENT_TAG_BLOCK_START if presence == 0 => {
            let kind = EventBlockKind::from_tag(block_kind).ok_or_else(malformed)?;
            EventRecord::BlockStart { block, kind }
        }
        EVENT_TAG_TEXT if no_usage && presence & 0x1c == 0 && presence & 1 != 0 => {
            EventRecord::Text {
                block,
                text: text.ok_or_else(malformed)?,
                signature,
            }
        }
        EVENT_TAG_THINKING if presence == EVENT_PRESENCE_TEXT => EventRecord::Thinking {
            block,
            text: text.ok_or_else(malformed)?,
        },
        EVENT_TAG_SIGNATURE if presence == EVENT_PRESENCE_SIGNATURE => EventRecord::Signature {
            block,
            signature: signature.ok_or_else(malformed)?,
        },
        EVENT_TAG_OPAQUE if presence == EVENT_PRESENCE_TEXT => EventRecord::Opaque {
            block,
            data: text.ok_or_else(malformed)?,
        },
        EVENT_TAG_IMAGE if presence == EVENT_PRESENCE_TEXT + EVENT_PRESENCE_NAME => {
            EventRecord::Image {
                block,
                media_type: name.ok_or_else(malformed)?,
                data: text.ok_or_else(malformed)?,
                url: String::new(),
            }
        }
        EVENT_TAG_IMAGE if presence == EVENT_PRESENCE_ID => EventRecord::Image {
            block,
            media_type: String::new(),
            data: String::new(),
            url: id.ok_or_else(malformed)?,
        },
        // The empty source is the fixed notice for an image the cross decoder
        // could not carry as bytes.
        EVENT_TAG_IMAGE if presence == 0 => EventRecord::Image {
            block,
            media_type: String::new(),
            data: String::new(),
            url: String::new(),
        },
        EVENT_TAG_TOOL_START
            if no_usage
                && (presence & 0x1f == 12 || presence & 0x1f == 14)
                && (presence & EVENT_PRESENCE_SIGNATURE != 0) == signature.is_some() =>
        {
            EventRecord::ToolStart {
                block,
                index: tool_index,
                id: id.ok_or_else(malformed)?,
                name: name.ok_or_else(malformed)?,
                signature,
            }
        }
        EVENT_TAG_TOOL_ARGS if presence == EVENT_PRESENCE_TEXT => EventRecord::ToolArgs {
            block,
            index: tool_index,
            text: text.ok_or_else(malformed)?,
        },
        EVENT_TAG_BLOCK_END if presence == 0 => EventRecord::BlockEnd { block },
        EVENT_TAG_USAGE if presence & !EVENT_USAGE_PRESENCE == 0 => {
            EventRecord::Usage(EventUsage {
                input: (usage_present & EVENT_PRESENCE_INPUT != 0).then_some(usage[0]),
                output: (usage_present & EVENT_PRESENCE_OUTPUT != 0).then_some(usage[1]),
                cached_read: (usage_present & EVENT_PRESENCE_CACHED_READ != 0).then_some(usage[2]),
                cache_write: (usage_present & EVENT_PRESENCE_CACHE_WRITE != 0).then_some(usage[3]),
                reasoning: (usage_present & EVENT_PRESENCE_REASONING != 0).then_some(usage[4]),
            })
        }
        EVENT_TAG_FINISH if presence == 0 || presence == EVENT_PRESENCE_STOP => {
            EventRecord::Finish {
                finish: EventFinish::from_tag(finish).ok_or_else(malformed)?,
                stop_sequence: stop,
            }
        }
        _ => return Err(malformed()),
    };
    Ok(Some(record))
}

/// Parse one edit envelope. Every selected string is borrowed from the caller's
/// bytes for this call and copied into an owned value; overlapping ranges are
/// charged against the single string section, so they cannot multiply copies.
fn parse_edits(blob: &[u8]) -> Result<EventEdits, EventCodecError> {
    let malformed = || EventCodecError::new(EventCodecIssue::Malformed, 0);
    if blob.len() < EVENT_EDIT_HEADER_BYTES || blob.len() > EVENT_MAX_EDIT_BYTES {
        return Err(malformed());
    }
    if read_u32(blob, 0) != EVENT_CODEC_FORMAT_VERSION {
        return Err(EventCodecError::new(
            EventCodecIssue::State,
            EVENT_DETAIL_VERSION,
        ));
    }
    let presence = read_u16(blob, 4);
    if read_u16(blob, 6) != 0 || presence & !EVENT_EDIT_PRESENCE_MASK != 0 {
        return Err(malformed());
    }
    let strings = &blob[EVENT_EDIT_HEADER_BYTES..];
    let mut copied = 0usize;
    let text = read_record_string(
        strings,
        read_u32(blob, 8),
        read_u32(blob, 12),
        presence & EVENT_EDIT_PRESENCE_TEXT != 0,
        &mut copied,
    )?;
    let signature = read_record_string(
        strings,
        read_u32(blob, 16),
        read_u32(blob, 20),
        presence & EVENT_EDIT_PRESENCE_SIGNATURE != 0,
        &mut copied,
    )?;
    let id = read_record_string(
        strings,
        read_u32(blob, 24),
        read_u32(blob, 28),
        presence & EVENT_EDIT_PRESENCE_ID != 0,
        &mut copied,
    )?;
    let name = read_record_string(
        strings,
        read_u32(blob, 32),
        read_u32(blob, 36),
        presence & EVENT_EDIT_PRESENCE_NAME != 0,
        &mut copied,
    )?;
    let stop_sequence = read_record_string(
        strings,
        read_u32(blob, 40),
        read_u32(blob, 44),
        presence & EVENT_EDIT_PRESENCE_STOP != 0,
        &mut copied,
    )?;
    Ok(EventEdits {
        text,
        signature,
        id,
        name,
        stop_sequence,
    })
}

fn serialize_step(step: &EncodeStep, out: &mut Vec<u8>) -> Result<(), EventCodecError> {
    if step.frames.len() > u32::MAX as usize {
        return Err(EventCodecError::new(EventCodecIssue::TooLarge, 0));
    }
    // The whole serialized envelope shares the 32 MiB bound, including the
    // step header and every per-frame length prefix, not only payload bytes.
    if step
        .envelope_len()
        .is_none_or(|len| len > EVENT_STREAM_MAX_STEP_BYTES)
    {
        return Err(EventCodecError::new(EventCodecIssue::TooLarge, 0));
    }
    let total = step.wire_len();
    out.clear();
    out.extend_from_slice(&EVENT_CODEC_FORMAT_VERSION.to_le_bytes());
    out.extend_from_slice(&(step.frames.len() as u32).to_le_bytes());
    out.extend_from_slice(&(total as u32).to_le_bytes());
    let mut flags = 0u32;
    if step.semantic {
        flags |= EVENT_ENCODE_SEMANTIC;
    }
    if step.terminal {
        flags |= EVENT_ENCODE_TERMINAL;
    }
    out.extend_from_slice(&flags.to_le_bytes());
    for frame in &step.frames {
        let len = u32::try_from(frame.len())
            .map_err(|_| EventCodecError::new(EventCodecIssue::TooLarge, 0))?;
        out.extend_from_slice(&len.to_le_bytes());
        out.extend_from_slice(frame);
    }
    Ok(())
}

/// Byte-format version of the coupled event codec. Startup compares it
/// independently from the decision ABI version.
#[no_mangle]
pub extern "C" fn sluice_event_codec_format_v1() -> u32 {
    EVENT_CODEC_FORMAT_VERSION
}

/// Create one single-owner event stream handle.
///
/// # Safety
/// Every pointer/length pair must describe a readable range for this call, and
/// `out` must be null or point to a writable handle pointer.
#[no_mangle]
pub unsafe extern "C" fn sluice_event_stream_new_v1(
    source_id: *const u8,
    source_id_len: usize,
    target_id: *const u8,
    target_id_len: usize,
    public_model: *const u8,
    public_model_len: usize,
    response_id: *const u8,
    response_id_len: usize,
    out: *mut *mut SluiceEventStream,
) -> u32 {
    guard_event_new(out, || {
        let parts = [
            (source_id as usize, source_id_len, EVENT_MAX_ID_BYTES),
            (target_id as usize, target_id_len, EVENT_MAX_ID_BYTES),
            (
                public_model as usize,
                public_model_len,
                EVENT_MAX_MODEL_BYTES,
            ),
            (response_id as usize, response_id_len, EVENT_MAX_MODEL_BYTES),
        ];
        for (address, len, bound) in parts {
            check_event_part(address, len, bound)?;
        }
        let (source, target, public_model, response_id) = unsafe {
            (
                text(source_id as usize, source_id_len),
                text(target_id as usize, target_id_len),
                text(public_model as usize, public_model_len),
                text(response_id as usize, response_id_len),
            )
        };
        let (source, target) = match (source, target) {
            (Ok(source), Ok(target)) => (source, target),
            _ => return Err(STATUS_INVALID_ARGUMENT),
        };
        let (public_model, response_id) = match (public_model, response_id) {
            (Ok(public_model), Ok(response_id)) => (public_model, response_id),
            _ => return Err(STATUS_INVALID_ARGUMENT),
        };
        let (source, target) = match (
            ConversationProtocol::from_id(source),
            ConversationProtocol::from_id(target),
        ) {
            (Some(source), Some(target)) => (source, target),
            _ => return Err(STATUS_INVALID_ARGUMENT),
        };
        let handle = Box::new(SluiceEventStream {
            stream: EventStream::new(source, target, public_model, response_id),
            decode_arena: Vec::new(),
            encode_arena: Vec::new(),
        });
        Ok(Box::into_raw(handle))
    })
}

/// Free one stream handle. A null handle is a no-op.
///
/// # Safety
/// `handle` must be null or the exact pointer from `sluice_event_stream_new_v1`,
/// and must be freed once.
#[no_mangle]
pub unsafe extern "C" fn sluice_event_stream_free_v1(handle: *mut SluiceEventStream) {
    if handle.is_null() {
        return;
    }
    // SAFETY: the caller contract supplies one Box from the matching new call.
    unsafe { drop(Box::from_raw(handle)) };
}

/// Feed one bounded source chunk. The returned records view remains valid until
/// the next decode call or handle free.
///
/// # Safety
/// `chunk` must describe a readable range for this call, `handle` must be a
/// live stream pointer, and `out` must be null or writable.
#[no_mangle]
pub unsafe extern "C" fn sluice_event_decode_next_v1(
    handle: *mut SluiceEventStream,
    chunk: *const u8,
    chunk_len: usize,
    eof: u32,
    out: *mut SluiceEventDecodeOutput,
) -> u32 {
    decode_event_call(false, handle, chunk, chunk_len, eof, out)
}

/// Session-mode decode: one frame whose record indices are handle-local refs.
/// A second frame is rejected until `sluice_event_finish_frame_v1` releases the
/// live frame.
///
/// # Safety
/// `chunk` must describe a readable range for this call, `handle` must be a
/// live stream pointer, and `out` must be null or writable.
#[no_mangle]
pub unsafe extern "C" fn sluice_event_decode_frame_v1(
    handle: *mut SluiceEventStream,
    chunk: *const u8,
    chunk_len: usize,
    eof: u32,
    out: *mut SluiceEventDecodeOutput,
) -> u32 {
    decode_event_call(true, handle, chunk, chunk_len, eof, out)
}

fn decode_event_call(
    session: bool,
    handle: *mut SluiceEventStream,
    chunk: *const u8,
    chunk_len: usize,
    eof: u32,
    out: *mut SluiceEventDecodeOutput,
) -> u32 {
    guard_event_decode(out, |out| {
        if handle.is_null() {
            return STATUS_INVALID_ARGUMENT;
        }
        if let Err(status) =
            check_event_part(chunk as usize, chunk_len, EVENT_STREAM_MAX_CHUNK_BYTES)
        {
            return status;
        }
        let chunk = unsafe { bytes(chunk as usize, chunk_len) };
        // SAFETY: handle is a live single-owner pointer for this call.
        let handle = unsafe { &mut *handle };
        let decoded = if session {
            handle.stream.decode_frame(chunk, eof != 0)
        } else {
            handle.stream.decode_next(chunk, eof != 0)
        };
        let step = match decoded {
            Ok(step) => step,
            Err(error) => {
                set_decode_error(out, error);
                return STATUS_OK;
            }
        };
        out.consumed = step.consumed;
        match step.outcome {
            DecodeOutcome::Frame(frame) => {
                out.state = EVENT_DECODE_FRAME;
                out.frame_index = frame.frame_index;
                if frame.source_terminal {
                    out.flags |= EVENT_FLAG_SOURCE_TERMINAL;
                }
                if let Err(error) = serialize_records(
                    &frame.records,
                    frame.observed_model.as_deref(),
                    &frame.facts,
                    &mut handle.decode_arena,
                ) {
                    set_decode_error(out, error);
                    return STATUS_OK;
                }
            }
            DecodeOutcome::NeedInput => out.state = EVENT_DECODE_NEED_INPUT,
            DecodeOutcome::End => out.state = EVENT_DECODE_END,
        }
        let (data, len) = arena_ptr(&mut handle.decode_arena);
        out.data = data;
        out.len = len;
        STATUS_OK
    })
}

/// Serialize one bounded encode step into the handle's encode arena. Every
/// stream emission shares this body so flags and bounds cannot diverge.
fn write_event_step(
    handle: &mut SluiceEventStream,
    step: &EncodeStep,
    out: &mut SluiceEventEncodeOutput,
) -> u32 {
    if let Err(error) = serialize_step(step, &mut handle.encode_arena) {
        set_encode_error(out, error);
        return STATUS_OK;
    }
    let mut flags = 0u32;
    if step.semantic {
        flags |= EVENT_ENCODE_SEMANTIC;
    }
    if step.terminal {
        flags |= EVENT_ENCODE_TERMINAL;
    }
    out.flags = flags;
    let (data, len) = arena_ptr(&mut handle.encode_arena);
    out.data = data;
    out.len = len;
    STATUS_OK
}

/// Encode one stream-order record. Pass a null `records` pointer to use the
/// retained decoded record; pass one versioned record envelope to materialize a
/// rewrite. The returned frames view remains valid until the next encode call or
/// handle free.
///
/// # Safety
/// `records` must be null or describe a readable range for this call, `handle`
/// must be a live stream pointer, and `out` must be null or writable.
#[no_mangle]
pub unsafe extern "C" fn sluice_event_encode_one_v1(
    handle: *mut SluiceEventStream,
    index: u64,
    records: *const u8,
    records_len: usize,
    out: *mut SluiceEventEncodeOutput,
) -> u32 {
    guard_event_encode(out, |out| {
        if handle.is_null() {
            return STATUS_INVALID_ARGUMENT;
        }
        let record = if records.is_null() {
            if records_len != 0 {
                return STATUS_INVALID_ARGUMENT;
            }
            None
        } else {
            if records_len == 0 || records_len > EVENT_MAX_RECORDS_BLOB_BYTES {
                return STATUS_INVALID_ARGUMENT;
            }
            let blob = unsafe { bytes(records as usize, records_len) };
            let parsed = match parse_records(blob) {
                Ok(Some(parsed)) => parsed,
                Ok(None) => return STATUS_INVALID_ARGUMENT,
                Err(error) => {
                    set_encode_error(out, error);
                    return STATUS_OK;
                }
            };
            Some(parsed)
        };
        // SAFETY: handle is a live single-owner pointer for this call.
        let handle = unsafe { &mut *handle };
        let step = match handle.stream.encode_one(index, record) {
            Ok(step) => step,
            Err(error) => {
                set_encode_error(out, error);
                return STATUS_OK;
            }
        };
        write_event_step(handle, &step, out)
    })
}

/// Flush the target terminal after a clean source EOF. The returned frames view
/// remains valid until the next encode call or handle free.
///
/// An over-bound tail is drained in bounded steps: an earlier call returns a
/// non-terminal step and the caller must call again. Only the step with the
/// terminal flag completes the target.
///
/// # Safety
/// `handle` must be a live stream pointer and `out` must be null or writable.
#[no_mangle]
pub unsafe extern "C" fn sluice_event_end_output_v1(
    handle: *mut SluiceEventStream,
    out: *mut SluiceEventEncodeOutput,
) -> u32 {
    guard_event_encode(out, |out| {
        if handle.is_null() {
            return STATUS_INVALID_ARGUMENT;
        }
        // SAFETY: handle is a live single-owner pointer for this call.
        let handle = unsafe { &mut *handle };
        let step = match handle.stream.end_output() {
            Ok(step) => step,
            Err(error) => {
                set_encode_error(out, error);
                return STATUS_OK;
            }
        };
        write_event_step(handle, &step, out)
    })
}

/// Session emission: encode one live source reference with a finite edit set.
/// `edits` is null only when `edit_mask` is zero; otherwise it is one versioned
/// edit envelope. The reference is not consumed.
///
/// # Safety
/// `edits` must be null or describe a readable range for this call, `handle`
/// must be a live stream pointer, and `out` must be null or writable.
#[no_mangle]
pub unsafe extern "C" fn sluice_event_emit_v1(
    handle: *mut SluiceEventStream,
    reference: u64,
    edit_mask: u32,
    edits: *const u8,
    edits_len: usize,
    out: *mut SluiceEventEncodeOutput,
) -> u32 {
    guard_event_encode(out, |out| {
        if handle.is_null() {
            return STATUS_INVALID_ARGUMENT;
        }
        let mask = match u16::try_from(edit_mask) {
            Ok(mask) => EventEditMask::from_bits(mask),
            Err(_) => {
                set_encode_error(
                    out,
                    EventCodecError::new(EventCodecIssue::State, EVENT_DETAIL_EDIT),
                );
                return STATUS_OK;
            }
        };
        let edits = if edits.is_null() {
            if edits_len != 0 {
                return STATUS_INVALID_ARGUMENT;
            }
            EventEdits::default()
        } else {
            if edits_len == 0 || edits_len > EVENT_MAX_EDIT_BYTES {
                return STATUS_INVALID_ARGUMENT;
            }
            let blob = unsafe { bytes(edits as usize, edits_len) };
            match parse_edits(blob) {
                Ok(edits) => edits,
                Err(error) => {
                    set_encode_error(out, error);
                    return STATUS_OK;
                }
            }
        };
        // SAFETY: handle is a live single-owner pointer for this call.
        let handle = unsafe { &mut *handle };
        let step = match handle.stream.emit(reference, mask, edits) {
            Ok(step) => step,
            Err(error) => {
                set_encode_error(out, error);
                return STATUS_OK;
            }
        };
        write_event_step(handle, &step, out)
    })
}

/// Session emission of a caller-supplied record with no source reference. It is
/// the detached-tail path after a clean EOF; `records` is one versioned record
/// envelope.
///
/// # Safety
/// `records` must describe a readable range for this call, `handle` must be a
/// live stream pointer, and `out` must be null or writable.
#[no_mangle]
pub unsafe extern "C" fn sluice_event_emit_value_v1(
    handle: *mut SluiceEventStream,
    records: *const u8,
    records_len: usize,
    out: *mut SluiceEventEncodeOutput,
) -> u32 {
    guard_event_encode(out, |out| {
        if handle.is_null() {
            return STATUS_INVALID_ARGUMENT;
        }
        if records.is_null() || records_len == 0 || records_len > EVENT_MAX_RECORDS_BLOB_BYTES {
            return STATUS_INVALID_ARGUMENT;
        }
        let blob = unsafe { bytes(records as usize, records_len) };
        let record = match parse_records(blob) {
            Ok(Some(record)) => record,
            Ok(None) => return STATUS_INVALID_ARGUMENT,
            Err(error) => {
                set_encode_error(out, error);
                return STATUS_OK;
            }
        };
        // SAFETY: handle is a live single-owner pointer for this call.
        let handle = unsafe { &mut *handle };
        let step = match handle.stream.emit_value(record) {
            Ok(step) => step,
            Err(error) => {
                set_encode_error(out, error);
                return STATUS_OK;
            }
        };
        write_event_step(handle, &step, out)
    })
}

/// Release the remaining references of the live session frame without emitting
/// anything. A skipped record's phase prelude still reaches the encoder.
///
/// # Safety
/// `handle` must be a live stream pointer and `out` must be null or writable.
#[no_mangle]
pub unsafe extern "C" fn sluice_event_finish_frame_v1(
    handle: *mut SluiceEventStream,
    out: *mut SluiceEventFrameStatus,
) -> u32 {
    guard_event_status(out, |out| {
        if handle.is_null() {
            return STATUS_INVALID_ARGUMENT;
        }
        // SAFETY: handle is a live single-owner pointer for this call.
        let handle = unsafe { &mut *handle };
        if let Err(error) = handle.stream.finish_frame() {
            out.code = event_code(error.issue);
            out.detail = u32::from(error.detail);
        }
        STATUS_OK
    })
}

// ---------------------------------------------------------------------------
// Non-stream response events (ordinary native backend)
// ---------------------------------------------------------------------------
//
// This surface is additive. It does not change ABI_VERSION, the decision output
// layout, the conversation request schema, or the stream event handle. The
// response event envelope is a separate fixed little-endian layout with its own
// startup version check.
//
// On a successful outcome `data`/`len` own the envelope or encoded response
// body. On a codec failure they own a fixed UTF-8 diagnostic sentence; neither
// the sentence nor any other field carries an upstream value. The caller copies
// what it needs and frees the pair once with `sluice_ffi_buffer_free`.

/// One response-events call result. `code` is zero on success; otherwise it is
/// one stable `ResponseCodecIssue` code.
#[repr(C)]
pub struct SluiceResponseEventsOutput {
    pub data: *mut u8,
    pub len: usize,
    pub code: u32,
    pub reserved: u32,
}

impl SluiceResponseEventsOutput {
    fn empty() -> Self {
        Self {
            data: ptr::null_mut(),
            len: 0,
            code: 0,
            reserved: 0,
        }
    }
}

fn guard_response_events<F>(out: *mut SluiceResponseEventsOutput, body: F) -> u32
where
    F: FnOnce(&mut SluiceResponseEventsOutput) -> u32,
{
    if out.is_null() {
        return STATUS_INVALID_ARGUMENT;
    }
    // SAFETY: the caller passed a writable struct of this exact layout.
    unsafe { *out = SluiceResponseEventsOutput::empty() };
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
                *out = SluiceResponseEventsOutput::empty();
            }
            STATUS_PANIC
        }
    };
    INSIDE_FFI.with(|active| active.set(inside));
    status
}

fn set_response_body(out: &mut SluiceResponseEventsOutput, body: Vec<u8>) {
    let boxed = body.into_boxed_slice();
    out.len = boxed.len();
    out.data = Box::into_raw(boxed) as *mut u8;
}

fn set_response_error(
    out: &mut SluiceResponseEventsOutput,
    error: response_events_codec::ResponseCodecError,
) {
    out.code = error.issue.code();
    set_response_body(out, error.detail.as_bytes().to_vec());
}

/// Byte-format version of the non-stream response event envelope. Startup
/// compares it independently from the decision ABI and the stream event codec.
#[no_mangle]
pub extern "C" fn sluice_response_events_format_v1() -> u32 {
    response_events_codec::RESPONSE_CODEC_FORMAT_VERSION
}

/// Version of the additive namespace-carrying response envelope. Startup
/// checks it independently from the v1 format and the decision ABI.
#[no_mangle]
pub extern "C" fn sluice_response_events_format_v2() -> u32 {
    response_events_codec::RESPONSE_CODEC_FORMAT_VERSION_V2
}

/// Strictly decode one complete successful response body into the fixed
/// response event envelope.
///
/// # Safety
/// `source_id` and `body` must describe readable ranges for this call, and
/// `out` must be null or writable.
#[no_mangle]
pub unsafe extern "C" fn sluice_response_events_decode_v1(
    source_id: *const u8,
    source_id_len: usize,
    body: *const u8,
    body_len: usize,
    out: *mut SluiceResponseEventsOutput,
) -> u32 {
    unsafe { response_events_decode(source_id, source_id_len, body, body_len, out, false, false) }
}

/// Additive v2 decode that accepts the namespace lane. The v1 export above
/// keeps its original layout and rejects a v2 envelope.
///
/// # Safety
/// `source_id` and `body` must describe readable ranges for this call, `out`
/// must be null or writable, and `out` must not overlap either input range.
#[no_mangle]
pub unsafe extern "C" fn sluice_response_events_decode_v2(
    source_id: *const u8,
    source_id_len: usize,
    body: *const u8,
    body_len: usize,
    out: *mut SluiceResponseEventsOutput,
) -> u32 {
    unsafe { response_events_decode(source_id, source_id_len, body, body_len, out, true, false) }
}

/// Decode one complete successful response body for the exact Chat-to-
/// Responses/Messages cross-wire pairs. The ordinary strict rules apply,
/// plus Chat's `message.images`/`image_url` output-image extension. A
/// same-wire or other-pair caller keeps
/// [`sluice_response_events_decode_v2`].
///
/// # Safety
/// The source-id and body pointer/length pairs must describe readable ranges
/// for this call, `out` must be null or writable, and `out` must not overlap
/// either input range.
#[no_mangle]
pub unsafe extern "C" fn sluice_response_events_decode_cross_v2(
    source_id: *const u8,
    source_id_len: usize,
    body: *const u8,
    body_len: usize,
    out: *mut SluiceResponseEventsOutput,
) -> u32 {
    unsafe { response_events_decode(source_id, source_id_len, body, body_len, out, true, true) }
}

#[allow(clippy::too_many_arguments)]
unsafe fn response_events_decode(
    source_id: *const u8,
    source_id_len: usize,
    body: *const u8,
    body_len: usize,
    out: *mut SluiceResponseEventsOutput,
    names: bool,
    cross: bool,
) -> u32 {
    guard_response_events(out, |out| {
        if let Err(status) = check_event_part(source_id as usize, source_id_len, EVENT_MAX_ID_BYTES)
        {
            return status;
        }
        if let Err(status) =
            check_event_part(body as usize, body_len, RESPONSE_EVENT_MAX_BODY_BYTES)
        {
            return status;
        }
        let source = match unsafe { text(source_id as usize, source_id_len) } {
            Ok(source) => source,
            Err(status) => return status,
        };
        let source = match ConversationProtocol::from_id(source) {
            Some(source) => source,
            None => return STATUS_INVALID_ARGUMENT,
        };
        let body = unsafe { bytes(body as usize, body_len) };
        let decoded = if cross {
            sluice_protocol::response_events::decode_response_events_with_chat_images(source, body)
        } else {
            sluice_protocol::response_events::decode_response_events(source, body)
        };
        match decoded {
            Ok(events) => {
                let encoded = if names {
                    response_events_codec::encode_envelope_v2(&events)
                } else {
                    response_events_codec::encode_envelope(&events)
                };
                match encoded {
                    Ok(envelope) => {
                        out.code = 0;
                        set_response_body(out, envelope);
                        STATUS_OK
                    }
                    Err(error) => {
                        set_response_error(out, error);
                        STATUS_OK
                    }
                }
            }
            Err(error) => {
                set_response_error(out, error.into());
                STATUS_OK
            }
        }
    })
}

/// Encode one fixed response event envelope for the selected target protocol.
///
/// # Safety
/// `target_id` and `events` must describe readable ranges for this call, and
/// `out` must be null or writable.
#[no_mangle]
pub unsafe extern "C" fn sluice_response_events_encode_v1(
    target_id: *const u8,
    target_id_len: usize,
    events: *const u8,
    events_len: usize,
    out: *mut SluiceResponseEventsOutput,
) -> u32 {
    guard_response_events(out, |out| {
        if let Err(status) = check_event_part(target_id as usize, target_id_len, EVENT_MAX_ID_BYTES)
        {
            return status;
        }
        if let Err(status) = check_event_part(
            events as usize,
            events_len,
            response_events_codec::RESPONSE_CODEC_MAX_EVENTS_BYTES,
        ) {
            return status;
        }
        let target = match unsafe { text(target_id as usize, target_id_len) } {
            Ok(target) => target,
            Err(status) => return status,
        };
        let target = match ConversationProtocol::from_id(target) {
            Some(target) => target,
            None => return STATUS_INVALID_ARGUMENT,
        };
        let events = unsafe { bytes(events as usize, events_len) };
        let events = match response_events_codec::decode_envelope(events) {
            Ok(events) => events,
            Err(error) => {
                set_response_error(out, error);
                return STATUS_OK;
            }
        };
        match sluice_protocol::response_events::encode_response_events(target, &events) {
            Ok(body) => {
                out.code = 0;
                set_response_body(out, body);
                STATUS_OK
            }
            Err(error) => {
                set_response_error(out, error.into());
                STATUS_OK
            }
        }
    })
}

// ---------------------------------------------------------------------------
// Legacy same-wire Chat projection (ordinary backend)
// ---------------------------------------------------------------------------
//
// This surface is additive. It does not change ABI_VERSION, the decision output
// layout, the conversation request schema, the stream event handle or the
// non-stream response event envelope. The Chat envelope is a separate fixed
// little-endian layout with its own startup version check.
//
// On a successful outcome `data`/`len` own the projection envelope. On a codec
// failure they own a fixed shape diagnostic, a fixed reasoning-collision
// diagnostic carrying only the declared-model fact, or a diagnostic sentence;
// none carries an upstream message. The caller copies what it needs and frees
// the pair once with `sluice_ffi_buffer_free`.

/// One Chat projection call result. `code` is zero on success; otherwise it is
/// one stable `ChatEventIssue` code.
#[repr(C)]
pub struct SluiceChatResponseOutput {
    pub data: *mut u8,
    pub len: usize,
    pub code: u32,
    pub reserved: u32,
}

impl SluiceChatResponseOutput {
    fn empty() -> Self {
        Self {
            data: ptr::null_mut(),
            len: 0,
            code: 0,
            reserved: 0,
        }
    }
}

fn guard_chat_response<F>(out: *mut SluiceChatResponseOutput, body: F) -> u32
where
    F: FnOnce(&mut SluiceChatResponseOutput) -> u32,
{
    if out.is_null() {
        return STATUS_INVALID_ARGUMENT;
    }
    // SAFETY: the caller passed a writable struct of this exact layout.
    unsafe { *out = SluiceChatResponseOutput::empty() };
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
                *out = SluiceChatResponseOutput::empty();
            }
            STATUS_PANIC
        }
    };
    INSIDE_FFI.with(|active| active.set(inside));
    status
}

fn set_chat_body(out: &mut SluiceChatResponseOutput, body: Vec<u8>) {
    let boxed = body.into_boxed_slice();
    out.len = boxed.len();
    out.data = Box::into_raw(boxed) as *mut u8;
}

fn set_chat_error(
    out: &mut SluiceChatResponseOutput,
    issue: chat_response_events_codec::ChatEventIssue,
    detail: &'static str,
) {
    out.code = issue.code();
    set_chat_body(out, detail.as_bytes().to_vec());
}

fn set_chat_shape_error(
    out: &mut SluiceChatResponseOutput,
    shape: &sluice_protocol::cross_stream::chat_response_events::ChatShapeError,
) {
    out.code = chat_response_events_codec::ChatEventIssue::Shape.code();
    match chat_response_events_codec::encode_shape_diagnostic(shape) {
        Ok(payload) => set_chat_body(out, payload),
        Err(error) => set_chat_error(out, error.issue, error.detail),
    }
}

fn set_chat_collision(
    out: &mut SluiceChatResponseOutput,
    model: &sluice_protocol::cross_stream::chat_response_events::ChatModelFact,
) {
    out.code = chat_response_events_codec::ChatEventIssue::ReasoningCollision.code();
    match chat_response_events_codec::encode_reasoning_collision(model) {
        Ok(payload) => set_chat_body(out, payload),
        Err(error) => set_chat_error(out, error.issue, error.detail),
    }
}

/// Byte-format version of the legacy Chat projection envelope. Startup compares
/// it independently from the decision ABI, the stream event codec and the
/// non-stream response event envelope.
#[no_mangle]
pub extern "C" fn sluice_chat_response_format_v1() -> u32 {
    chat_response_events_codec::CHAT_EVENT_FORMAT_VERSION
}

/// Project one complete Chat body or SSE data payload into the fixed Chat event
/// envelope. The configured reasoning member is empty for the canonical
/// `reasoning_content` behavior. No production gateway path calls this yet.
///
/// # Safety
/// `reasoning_field` and `data` must describe readable ranges for this call,
/// and `out` must be null or writable.
#[no_mangle]
pub unsafe extern "C" fn sluice_chat_response_project_v1(
    stream: u32,
    reasoning_field: *const u8,
    reasoning_field_len: usize,
    data: *const u8,
    data_len: usize,
    out: *mut SluiceChatResponseOutput,
) -> u32 {
    guard_chat_response(out, |out| {
        if stream > 1 {
            return STATUS_INVALID_ARGUMENT;
        }
        if let Err(status) = check_event_part(
            reasoning_field as usize,
            reasoning_field_len,
            chat_response_events_codec::CHAT_EVENT_MAX_REASONING_FIELD_BYTES,
        ) {
            return status;
        }
        let stream = stream == 1;
        let limit = if stream {
            sluice_protocol::cross_stream::chat_response_events::CHAT_STREAM_DATA_LIMIT
        } else {
            sluice_protocol::cross_stream::chat_response_events::CHAT_BODY_LIMIT
        };
        if let Err(status) = check_event_part(data as usize, data_len, limit) {
            return status;
        }
        let reasoning_field = match unsafe { text(reasoning_field as usize, reasoning_field_len) } {
            Ok(value) => value,
            Err(status) => return status,
        };
        let data = unsafe { bytes(data as usize, data_len) };
        let mut codec = ChatResponseCodec::new(stream, reasoning_field);
        match codec.project(data) {
            Ok(projection) => {
                let event =
                    chat_response_events_codec::ChatResponseEvent::from_projection(projection);
                match chat_response_events_codec::encode_event(&event) {
                    Ok(envelope) => {
                        out.code = 0;
                        set_chat_body(out, envelope);
                        STATUS_OK
                    }
                    Err(error) => {
                        set_chat_error(out, error.issue, error.detail);
                        STATUS_OK
                    }
                }
            }
            Err(ChatCodecError::TooLarge) => {
                set_chat_error(
                    out,
                    chat_response_events_codec::ChatEventIssue::TooLarge,
                    "chat projection exceeds a documented bound",
                );
                STATUS_OK
            }
            Err(ChatCodecError::ReasoningFieldCollision(model)) => {
                set_chat_collision(out, &model);
                STATUS_OK
            }
            Err(ChatCodecError::Shape(shape)) => {
                set_chat_shape_error(out, &shape);
                STATUS_OK
            }
        }
    })
}

/// One single-owner streaming Chat projector. It preserves the cross-frame
/// tool identity state, so callers must pass frames in order and free it
/// exactly once.
pub struct SluiceChatResponseStream {
    inner: chat_response_events_codec::ChatResponseStream,
}

fn guard_chat_stream_new<F>(out: *mut *mut SluiceChatResponseStream, body: F) -> u32
where
    F: FnOnce() -> Result<*mut SluiceChatResponseStream, u32>,
{
    if out.is_null() {
        return STATUS_INVALID_ARGUMENT;
    }
    // SAFETY: the caller passed a writable pointer of this exact layout.
    unsafe { *out = ptr::null_mut() };
    install_panic_hook();
    let inside = INSIDE_FFI.with(|active| active.replace(true));
    let status = match catch_unwind(AssertUnwindSafe(body)) {
        Ok(Ok(handle)) => {
            // SAFETY: same writable pointer.
            unsafe { *out = handle };
            STATUS_OK
        }
        Ok(Err(status)) => status,
        Err(_) => STATUS_PANIC,
    };
    INSIDE_FFI.with(|active| active.set(inside));
    status
}

/// Create one streaming Chat projector. The configured reasoning member is
/// empty for the canonical `reasoning_content` behavior. No production gateway
/// path calls this yet.
///
/// # Safety
/// `reasoning_field` must describe a readable range for this call, and `out`
/// must be null or writable.
#[no_mangle]
pub unsafe extern "C" fn sluice_chat_response_stream_new_v1(
    reasoning_field: *const u8,
    reasoning_field_len: usize,
    out: *mut *mut SluiceChatResponseStream,
) -> u32 {
    guard_chat_stream_new(out, || {
        check_event_part(
            reasoning_field as usize,
            reasoning_field_len,
            chat_response_events_codec::CHAT_EVENT_MAX_REASONING_FIELD_BYTES,
        )?;
        let reasoning_field = unsafe { text(reasoning_field as usize, reasoning_field_len) }
            .map_err(|_| STATUS_INVALID_ARGUMENT)?;
        let inner = chat_response_events_codec::ChatResponseStream::new(reasoning_field);
        Ok(Box::into_raw(Box::new(SluiceChatResponseStream { inner })))
    })
}

/// Project one Chat SSE data payload through a streaming handle. The handle
/// keeps the cross-frame tool identity state.
///
/// # Safety
/// `handle` must be the exact live pointer from
/// `sluice_chat_response_stream_new_v1`, `data` must describe a readable range
/// for this call, and `out` must be null or writable.
#[no_mangle]
pub unsafe extern "C" fn sluice_chat_response_stream_project_v1(
    handle: *mut SluiceChatResponseStream,
    data: *const u8,
    data_len: usize,
    out: *mut SluiceChatResponseOutput,
) -> u32 {
    if out.is_null() {
        return STATUS_INVALID_ARGUMENT;
    }
    if handle.is_null() {
        // SAFETY: out is non-null and writable by the caller contract.
        unsafe { *out = SluiceChatResponseOutput::empty() };
        return STATUS_INVALID_ARGUMENT;
    }
    guard_chat_response(out, |out| {
        if let Err(status) = check_event_part(
            data as usize,
            data_len,
            sluice_protocol::cross_stream::chat_response_events::CHAT_STREAM_DATA_LIMIT,
        ) {
            return status;
        }
        let data = unsafe { bytes(data as usize, data_len) };
        // SAFETY: the caller contract supplies one live single-owner handle.
        let handle = unsafe { &mut *handle };
        match handle.inner.project(data) {
            Ok(envelope) => {
                out.code = 0;
                set_chat_body(out, envelope);
                STATUS_OK
            }
            Err(chat_response_events_codec::ChatProjectionFailure::TooLarge) => {
                set_chat_error(
                    out,
                    chat_response_events_codec::ChatEventIssue::TooLarge,
                    "chat projection exceeds a documented bound",
                );
                STATUS_OK
            }
            Err(chat_response_events_codec::ChatProjectionFailure::ReasoningCollision(model)) => {
                set_chat_collision(out, &model);
                STATUS_OK
            }
            Err(chat_response_events_codec::ChatProjectionFailure::Shape(shape)) => {
                set_chat_shape_error(out, &shape);
                STATUS_OK
            }
            Err(chat_response_events_codec::ChatProjectionFailure::Malformed(detail)) => {
                set_chat_error(
                    out,
                    chat_response_events_codec::ChatEventIssue::Malformed,
                    detail,
                );
                STATUS_OK
            }
        }
    })
}

/// Free one streaming Chat projector. A null pointer is a no-op.
///
/// # Safety
/// `handle` must be null or the exact pointer from
/// `sluice_chat_response_stream_new_v1` and must be freed once.
#[no_mangle]
pub unsafe extern "C" fn sluice_chat_response_stream_free_v1(
    handle: *mut SluiceChatResponseStream,
) {
    if handle.is_null() {
        return;
    }
    // SAFETY: the caller contract supplies one boxed handle.
    drop(unsafe { Box::from_raw(handle) });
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
    fn serialized_encode_step_counts_header_and_frame_prefixes() {
        let mut step = EncodeStep {
            frames: vec![vec![0u8; EVENT_STREAM_MAX_STEP_BYTES - 16]],
            semantic: false,
            terminal: false,
        };
        let mut out = Vec::new();
        let error = serialize_step(&step, &mut out).unwrap_err();
        assert_eq!(error.issue, EventCodecIssue::TooLarge);
        assert!(out.is_empty(), "oversized output must not reach the wire");
        // The payload alone is below the bound; the whole envelope is not.
        assert!(step.wire_len() < EVENT_STREAM_MAX_STEP_BYTES);
        step.frames.clear();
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

    #[test]
    fn conversation_v1_keeps_messages_tool_names_and_v2_returns_plain_aliases() {
        let long_name = format!("{}z", "a".repeat(72));
        let body = format!(
            r#"{{"model":"wire","max_tokens":64,"tools":[{{"name":"{long_name}","description":"Synthetic lookup.","input_schema":{{"type":"object"}}}}],"messages":[{{"role":"user","content":"Synthetic question."}}]}}"#
        );
        let options = br#"{"model":"wire","stream":false,"strict":true,"chat_reasoning_field":"","default_max_tokens":64}"#;
        let source = b"anthropic-messages";
        for target in [&b"openai-chat"[..], &b"openai-responses"[..]] {
            let mut out1 = SluiceConversationOutput::empty();
            // SAFETY: every input range and the output are live for the call.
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
                    &mut out1,
                )
            };
            assert_eq!(status, STATUS_OK);
            assert_eq!((out1.status, out1.code), (200, CONVERSATION_CODE_NONE));
            // SAFETY: the call initialized the pair for the non-empty body.
            let v1_body = unsafe { std::slice::from_raw_parts(out1.data, out1.len) };
            let v1_text = std::str::from_utf8(v1_body).expect("v1 body is UTF-8");
            let original_field = format!("\"name\":\"{long_name}\"");
            assert!(
                v1_text.contains(&original_field),
                "v1 must keep the original Messages tool name: {v1_text}"
            );
            // SAFETY: free the pairs returned by the v1 call exactly once.
            unsafe {
                sluice_ffi_buffer_free(out1.data, out1.len);
                sluice_ffi_buffer_free(out1.field, out1.field_len);
            }

            let mut out2 = SluiceConversationOutputV2::empty();
            // SAFETY: every input range and the output are live for the call.
            let status = unsafe {
                sluice_conversation_request_v2(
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
                    &mut out2,
                )
            };
            assert_eq!(status, STATUS_OK);
            assert_eq!((out2.status, out2.code), (200, CONVERSATION_CODE_NONE));
            assert_eq!(out2.names_count, 1);
            assert!(out2.names_len > 0 && !out2.names.is_null());
            let mut names = ToolNameMap::default();
            // SAFETY: the call initialized names/names_len.
            let raw_names = unsafe { std::slice::from_raw_parts(out2.names, out2.names_len) };
            tool_names_codec::decode(&mut names, raw_names).expect("v2 alias table decodes");
            let alias = names
                .alias("", &long_name)
                .expect("plain alias maps the original long name")
                .to_string();
            assert_eq!(alias.len(), 64);
            assert_ne!(alias, long_name);
            assert_eq!(names.restore_plain(&alias), Some(long_name.as_str()));
            assert!(!names.is_custom(&alias));
            // SAFETY: the call initialized the body pair for the non-empty body.
            let v2_body = unsafe { std::slice::from_raw_parts(out2.data, out2.len) };
            let v2_text = std::str::from_utf8(v2_body).expect("v2 body is UTF-8");
            let alias_field = format!("\"name\":\"{alias}\"");
            assert!(
                v2_text.contains(&alias_field),
                "v2 must use the generated alias: {v2_text}"
            );
            assert!(
                !v2_text.contains(&long_name),
                "v2 must not send the original long name: {v2_text}"
            );
            // SAFETY: free the pairs returned by the v2 call exactly once.
            unsafe {
                sluice_ffi_buffer_free(out2.data, out2.len);
                sluice_ffi_buffer_free(out2.field, out2.field_len);
                sluice_ffi_buffer_free(out2.names, out2.names_len);
            }
        }
    }

    #[test]
    fn conversation_v2_alias_table_overflow_is_a_typed_failure_without_publication() {
        use std::fmt::Write as _;

        // 5141 plain entries with 128-byte original names encode to 204 bytes
        // per entry plus the 4-byte count: 1,048,768 bytes, just over the fixed
        // 1 MiB alias-table limit. 5140 entries remain within the bound.
        let suffix = "a".repeat(82);
        let mut body = String::from(r#"{"model":"wire","max_tokens":64,"tools":["#);
        for index in 0..5141usize {
            if index != 0 {
                body.push(',');
            }
            let name = format!("{index:046}{suffix}");
            write!(
                &mut body,
                r#"{{"name":"{name}","input_schema":{{"type":"object"}}}}"#
            )
            .unwrap();
        }
        // Source cache-control is counted before encoding. The target encoder
        // would drop both the foreign thinking text and its signature.
        body.push_str(
            r#"],"messages":[
                {"role":"user","content":[{"type":"text","text":"Synthetic question.","cache_control":{"type":"ephemeral"}}]},
                {"role":"assistant","content":[{"type":"thinking","thinking":"Synthetic reasoning.","signature":"synthetic-signature"},{"type":"text","text":"Synthetic answer."}]},
                {"role":"user","content":"Synthetic follow-up."}
            ]}"#,
        );
        let options = br#"{"model":"wire","stream":false,"strict":true,"chat_reasoning_field":"","default_max_tokens":64}"#;
        let source = b"anthropic-messages";
        let target = b"openai-chat";
        let mut out = SluiceConversationOutputV2::empty();
        // SAFETY: every input range and the output are live for the call.
        let status = unsafe {
            sluice_conversation_request_v2(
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
                8 << 20,
                &mut out,
            )
        };
        assert_eq!(status, STATUS_OK);
        assert_eq!(out.status, 400);
        assert_eq!(out.code, CONVERSATION_CODE_TOO_LARGE);
        assert_eq!(out.flags, 0);
        assert!(out.data.is_null() && out.len == 0);
        assert!(out.field.is_null() && out.field_len == 0);
        assert!(out.names.is_null() && out.names_len == 0);
        assert_eq!(out.names_count, 0);
        assert_eq!(out.reserved, 0);
        assert_eq!(out.cache_control_losses, 1);
        assert_eq!(out.thinking_losses, 0);
        assert_eq!(out.thinking_signature_losses, 0);
        assert_eq!(out.losses, 0);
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
