// SPDX-License-Identifier: Apache-2.0
//! Fixed C projection of one bounded error unit into typed failure evidence.
//!
//! `sluice_protocol::error_map::error_evidence` owns the validation and finite
//! payload rules. This module only turns its typed result into the fixed
//! scalars and two owned byte pairs the Go boundary copies. The protocol, the
//! transport origin and the source facts are inputs; a payload can never select
//! them. No scope, penalty, fallback, cooldown or configured-provider rule is
//! projected.
//!
//! The message and raw usage pairs are independent owned copies. The caller
//! copies whatever it retains and frees each non-null pair exactly once with
//! `sluice_ffi_buffer_free`. The transient message is never persisted, logged or
//! returned to a client without the caller's existing sanitization rules.

use sluice_protocol::error_map::error_evidence::{
    project_error_unit, ErrorUnit, ErrorUnitError, FailureClass, FailureEvidence, UnknownField,
    UnknownFieldLocation, MAX_ERROR_UNIT_BYTES,
};
use sluice_protocol::{FailureOrigin, Protocol};

/// Format version checked by startup independently of the decision ABI.
///
/// Version 2 adds the payload-only insufficient-credits denial-shape flag.
/// Version 3 adds the exact request-body-size flag.
pub const FAILURE_EVIDENCE_FORMAT_VERSION: u32 = 3;

/// Complete error-unit bound. This is the same exact 64 KiB reader bound the
/// existing Go failure path uses: exactly this many bytes are accepted.
pub const MAX_UNIT_BYTES: usize = MAX_ERROR_UNIT_BYTES;

/// Protocol ids are fixed short tokens.
pub const MAX_ID_BYTES: usize = 64;

/// The fixed transport position ids accepted by the bridge.
pub const ORIGIN_HTTP_RESPONSE: u32 = 0;
pub const ORIGIN_SUCCESS_BODY: u32 = 1;
pub const ORIGIN_STREAM_FRAME: u32 = 2;
pub const ORIGIN_MAX: u32 = ORIGIN_STREAM_FRAME;

/// The only SSE event spellings that participate in shape evidence. Any other
/// event name is treated as absent, exactly like the evidence layer.
pub const EVENT_NONE: u32 = 0;
pub const EVENT_ERROR: u32 = 1;
pub const EVENT_RESPONSE_FAILED: u32 = 2;
pub const EVENT_MAX: u32 = EVENT_RESPONSE_FAILED;

/// Fixed boolean evidence bits.
pub const FLAG_AMBIGUOUS_403: u32 = 1 << 0;
pub const FLAG_DECLARED: u32 = 1 << 1;
pub const FLAG_PROVISIONAL: u32 = 1 << 2;
pub const FLAG_CONTEXT_OVERFLOW: u32 = 1 << 3;
pub const FLAG_RATE_LIMIT_SIGNAL: u32 = 1 << 4;
pub const FLAG_QUOTA_SIGNAL: u32 = 1 << 5;
pub const FLAG_IMAGE_REFUSAL_VETO: u32 = 1 << 6;
pub const FLAG_INVALID_ENCRYPTED_CONTENT: u32 = 1 << 7;
pub const FLAG_CHAT_STATUS_CANDIDATE: u32 = 1 << 8;
pub const FLAG_UNKNOWN_MESSAGE_INDEX: u32 = 1 << 9;
pub const FLAG_INSUFFICIENT_CREDITS_SHAPE: u32 = 1 << 10;
pub const FLAG_REQUEST_BODY_TOO_LARGE: u32 = 1 << 11;

pub const FLAG_MASK: u32 = FLAG_AMBIGUOUS_403
    | FLAG_DECLARED
    | FLAG_PROVISIONAL
    | FLAG_CONTEXT_OVERFLOW
    | FLAG_RATE_LIMIT_SIGNAL
    | FLAG_QUOTA_SIGNAL
    | FLAG_IMAGE_REFUSAL_VETO
    | FLAG_INVALID_ENCRYPTED_CONTENT
    | FLAG_CHAT_STATUS_CANDIDATE
    | FLAG_UNKNOWN_MESSAGE_INDEX
    | FLAG_INSUFFICIENT_CREDITS_SHAPE
    | FLAG_REQUEST_BODY_TOO_LARGE;

/// One projection ready for the fixed C struct. Optional strings are owned by
/// the caller of this helper.
pub struct Projection {
    pub class: u8,
    pub evidence: u8,
    pub flags: u32,
    pub chat_status_candidate: u16,
    pub unknown_field: u8,
    pub unknown_location: u8,
    pub message_index: u64,
    pub message: Option<Vec<u8>>,
    pub usage: Option<Vec<u8>>,
}

/// Project one complete bounded unit. A malformed or truncated payload still
/// yields its status-only / shape evidence exactly as the evidence layer says;
/// only an over-bound unit is a projection error.
pub fn project(
    protocol: Protocol,
    origin: FailureOrigin,
    status: u16,
    event: Option<&str>,
    provisional: bool,
    body: &[u8],
) -> Result<Projection, ErrorUnitError> {
    let evidence = project_error_unit(ErrorUnit {
        protocol,
        origin,
        status,
        event,
        provisional,
        body,
    })?;

    let mut flags = 0u32;
    if evidence.ambiguous_403 {
        flags |= FLAG_AMBIGUOUS_403;
    }
    if evidence.declared {
        flags |= FLAG_DECLARED;
    }
    if evidence.provisional {
        flags |= FLAG_PROVISIONAL;
    }
    if evidence.context_overflow {
        flags |= FLAG_CONTEXT_OVERFLOW;
    }
    if evidence.rate_limit_signal {
        flags |= FLAG_RATE_LIMIT_SIGNAL;
    }
    if evidence.quota_signal {
        flags |= FLAG_QUOTA_SIGNAL;
    }
    if evidence.image_refusal_veto {
        flags |= FLAG_IMAGE_REFUSAL_VETO;
    }
    if evidence.request_body_too_large {
        flags |= FLAG_REQUEST_BODY_TOO_LARGE;
    }
    if evidence.invalid_encrypted_content {
        flags |= FLAG_INVALID_ENCRYPTED_CONTENT;
    }
    if evidence.insufficient_credits_shape {
        flags |= FLAG_INSUFFICIENT_CREDITS_SHAPE;
    }

    let chat_status_candidate = evidence.chat_status_candidate.unwrap_or(0);
    if evidence.chat_status_candidate.is_some() {
        flags |= FLAG_CHAT_STATUS_CANDIDATE;
    }
    let message_index = evidence
        .unknown_field
        .message_index
        .and_then(|index| u64::try_from(index).ok())
        .unwrap_or(0);
    if evidence.unknown_field.message_index.is_some() {
        flags |= FLAG_UNKNOWN_MESSAGE_INDEX;
    }

    Ok(Projection {
        class: class_id(evidence.class),
        evidence: evidence_id(evidence.evidence),
        flags,
        chat_status_candidate,
        unknown_field: unknown_field_id(evidence.unknown_field.field),
        unknown_location: unknown_location_id(evidence.unknown_field.location),
        message_index,
        message: evidence.upstream_message.map(String::into_bytes),
        usage: evidence
            .raw_usage
            .map(|usage| usage.as_raw().get().as_bytes().to_vec()),
    })
}

fn class_id(class: FailureClass) -> u8 {
    match class {
        FailureClass::None => 0,
        FailureClass::Request => 1,
        FailureClass::Context => 2,
        FailureClass::Content => 3,
        FailureClass::Unknown401 => 4,
        FailureClass::Unknown402 => 5,
        FailureClass::Unknown403 => 6,
        FailureClass::Unknown404 => 7,
        FailureClass::Temporary => 8,
        FailureClass::RateLimit => 9,
        FailureClass::Model => 10,
        FailureClass::Capability => 11,
        FailureClass::Credential => 12,
        FailureClass::Account => 13,
        FailureClass::Quota => 14,
    }
}

fn evidence_id(evidence: FailureEvidence) -> u8 {
    match evidence {
        FailureEvidence::None => 0,
        FailureEvidence::HttpStatus => 1,
        FailureEvidence::ChatProtocol => 2,
        FailureEvidence::NativeProtocol => 3,
    }
}

fn unknown_field_id(field: UnknownField) -> u8 {
    match field {
        UnknownField::None => 0,
        UnknownField::PromptCacheKey => 1,
        UnknownField::SafetyIdentifier => 2,
        UnknownField::Store => 3,
        UnknownField::PromptCacheRetention => 4,
        UnknownField::StreamOptions => 5,
        UnknownField::Thinking => 6,
        UnknownField::Reasoning => 7,
        UnknownField::ReasoningEffort => 8,
        UnknownField::ChatTemplateKwargs => 9,
        UnknownField::EnableThinking => 10,
        UnknownField::ReasoningContent => 11,
        UnknownField::ReasoningDetails => 12,
    }
}

fn unknown_location_id(location: UnknownFieldLocation) -> u8 {
    match location {
        UnknownFieldLocation::None => 0,
        UnknownFieldLocation::TopLevel => 1,
        UnknownFieldLocation::AssistantMessage => 2,
        UnknownFieldLocation::Bare => 3,
    }
}
