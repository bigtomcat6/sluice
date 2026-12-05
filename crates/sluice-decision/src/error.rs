//! Classification of non-2xx upstream replies.
//!
//! The status remains authoritative. A body is read only where the vendor
//! documents a stable meaning (Gemini request-level safety blocks) and vendor
//! text is never returned.

use crate::json::JsonDoc;
use crate::model::{ErrorCode, Protocol, UpstreamError};

pub(crate) fn translate_error(
    upstream: Protocol,
    _client: Protocol,
    upstream_status: u16,
    upstream_body: &[u8],
) -> UpstreamError {
    if upstream == Protocol::SystemOne {
        return UpstreamError {
            status: upstream_status,
            code: ErrorCode::UpstreamRejected,
        };
    }
    if upstream == Protocol::GeminiDecisions && upstream_status == 400 {
        if let Some(true) = gemini_safety_block(upstream_body) {
            return UpstreamError {
                status: 400,
                code: ErrorCode::ContentBlocked,
            };
        }
    }
    UpstreamError {
        status: upstream_status,
        code: ErrorCode::UpstreamFailed,
    }
}

fn gemini_safety_block(body: &[u8]) -> Option<bool> {
    let doc = JsonDoc::parse(body).ok()?;
    let error = doc.root().get("error")?.as_object()?;
    let code = error
        .iter()
        .find_map(|(name, value)| (name == "code").then(|| value.as_str()).flatten())?;
    Some(matches!(
        code,
        "safety" | "prohibited_content" | "blocklist" | "image_safety" | "content_blocked"
    ))
}

/// A documented Gemini `prompt_feedback` block on an HTTP 200 body.
pub(crate) fn gemini_prompt_feedback(body: &[u8]) -> Option<bool> {
    let doc = JsonDoc::parse(body).ok()?;
    let root = doc.root().as_object()?;
    let feedback = root
        .iter()
        .find_map(|(name, value)| (name == "prompt_feedback").then_some(value))?
        .as_object()?;
    let reason = feedback
        .iter()
        .find_map(|(name, value)| (name == "block_reason").then(|| value.as_str()).flatten())?;
    Some(matches!(
        reason,
        "safety"
            | "other"
            | "blocklist"
            | "prohibited_content"
            | "image_safety"
            | "content_blocked"
    ))
}

pub(crate) fn _client_is_used(_: Protocol) {}
