// SPDX-License-Identifier: Apache-2.0
//! Public full-request encoding into a caller-owned buffer.
//!
//! [`RequestView::build`] validates one inbound request and retains compact
//! borrowed parts or canonical state. If a borrowed source needs canonical
//! encoding, the view caches that decode for subsequent plans.
//! [`PublicRequestPlan`] is immutable and reports its exact output size before
//! [`PublicRequestPlan::encode_into`] appends to a caller `Vec`.
//!
//! Direct writers cover subsets of the six directed Chat, Responses and
//! Messages lanes, including pictures and reasoning history.
//! All other pairs, carry replays, and unsupported shapes use the canonical
//! value encoder, still from the view's one source validation. The
//! [`PublicRequestOutcome::direct`] flag is true only when no complete target
//! `serde_json::Value` tree was built.
//!
//! Source validation and target refusal are deliberately separate. A plain
//! client shape the canonical source decoder accepts (for example Chat
//! `metadata`/`tool_choice`/`response_format`/PDF, Messages adaptive thinking,
//! `output_config.effort`/stop/PDF, or Responses `text`/`include`/
//! `client_metadata`/multi-summary history) always builds a view; it simply
//! falls back to the canonical source form when no borrowed target writer
//! covers it. Canonical source refusals such as Messages `cache_control`,
//! `metadata.user_id`, a mid-message system turn, or Responses compaction and
//! item references remain refusals and are never widened or stripped.
//! Responses namespace and custom declarations, including their history, are
//! canonical-accepted shapes; this view falls back for them so the alias map
//! and custom kind have one authority.

use std::borrow::Cow;
use std::io::{self, Write};
use std::ops::Deref;

use crate::adapter::AdapterError;
use crate::protocol::Protocol;
use crate::snapshot::{BodyOverrides, RequestSnapshot, SELECTED_REQUEST_MAX_BYTES};

use super::{
    apply_messages_tool_name_aliases, apply_target_policy, check_original_image_admission,
    completed_request_losses, encode_request_value_with_removed, messages_tool_name_collision,
    messages_tool_names_need_alias, resolve_target_max_tokens, restore_carry,
    validate_chat_responses, validate_messages_chat, validate_responses_chat, validate_target_max,
    write_chat_messages, write_chat_responses, write_messages_chat, write_messages_responses,
    write_request_value, write_responses_chat, write_responses_messages, CarryRecord,
    ChatResponsesShape, EncodeOptions, MessagesChatShape, RequestConversionError,
    RequestConversionFailure, RequestIr, RequestLoss, RequestLosses, RequestNumbers,
    RequestReasoning, ResponsesChatShape, TargetPolicy, UnknownField,
};

pub(super) mod raw;
mod view;
use view::{decode_canonical, CanonicalState, ViewBody};
pub use view::{
    inspect_public_request, BorrowedRequestImage, BorrowedRequestPart, BorrowedRequestThinking,
    RequestView,
};

/// Frozen policy for one public request conversion.
///
/// The fields mirror [`super::RequestOptions`] and add the target top-level merge
/// controls used by the gateway's final assembly.
#[derive(Clone)]
pub struct PublicRequestOptions<'a> {
    /// Effective wire model.
    pub model: &'a str,
    /// Stream mode frozen at admission.
    pub stream: bool,
    /// The body's own stream flag, validated by [`RequestSnapshot::parse`].
    pub body_stream: bool,
    /// Output limit used only when the target requires one and the source has
    /// none.
    pub default_max_tokens: Option<i64>,
    /// Exact account override; replaces the source output limit.
    pub max_tokens_override: Option<i64>,
    /// Resolved thinking intent. `None` clears every source reasoning control.
    pub intent: Option<RequestReasoning>,
    /// Admit the official target's `max` reasoning level.
    pub allow_max_effort: bool,
    /// The public path always converts strictly; a non-strict request is
    /// rejected instead of silently dropping data.
    pub strict: bool,
    /// Assistant reasoning field on a Chat target. Empty means the target
    /// cannot carry reasoning history.
    pub chat_reasoning_field: &'a str,
    /// The admitted output bound when the caller checks it.
    pub output_limit: Option<i64>,
    /// Raw target top-level fields. Overrides replace the generated field;
    /// defaults fill a missing known field. `model` and `stream` are structural
    /// and cannot be replaced.
    pub overrides: &'a BodyOverrides,
    /// Target top-level fields to drop. An override of the same key wins; a
    /// bare removal also suppresses a default. `model` and `stream` are never
    /// removed.
    pub removed: &'a [&'a str],
    /// Admitted carry-restore records. A non-empty list always uses the
    /// canonical converter, which owns restore validation and losses.
    pub carry: &'a [CarryRecord],
    /// Maximum bytes this call may append to the caller buffer.
    pub hard_cap: usize,
}

/// One successful public request encode.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct PublicRequestOutcome {
    /// True when a borrowed snapshot writer produced the body without a
    /// complete target `serde_json::Value` tree. False means the canonical
    /// converter was used.
    pub direct: bool,
    /// The fixed hint-loss observation the gateway's request log reports.
    pub dropped_hints: bool,
    /// Every completed request-loss observation.
    pub losses: RequestLosses,
    /// Reversible tool-name aliases used by this conversion: namespace or
    /// custom flattening and shortened long ordinary Messages names. Empty
    /// for every request that declared none.
    pub tool_names: crate::tool_names::ToolNameMap,
    /// Value-free source unknown-member paths stripped by the conversion.
    /// Sorted and deduplicated RFC 6901 pointers.
    pub unknown_fields: Vec<UnknownField>,
}

struct PublicOutput<'a> {
    out: &'a mut Vec<u8>,
    start: usize,
    limit: usize,
    hint: usize,
}

impl<'a> PublicOutput<'a> {
    fn new(out: &'a mut Vec<u8>, limit: usize, hint: usize) -> Self {
        let start = out.len();
        Self {
            out,
            start,
            limit,
            hint: hint.min(limit),
        }
    }

    fn appended(&self) -> usize {
        self.out.len() - self.start
    }
}

impl Write for PublicOutput<'_> {
    fn write(&mut self, bytes: &[u8]) -> io::Result<usize> {
        if bytes.len() > self.limit - self.appended() {
            return Err(io::Error::other("public request output bound"));
        }
        let needed = self.out.len() + bytes.len();
        if needed > self.out.capacity() {
            // Grow with the same modest headroom as the owned borrowed lane.
            // The caller cap still bounds both growth and runaway output.
            let headroom = (self.out.capacity().saturating_sub(self.start) / 16).max(4096);
            let reserve_to = needed
                .max(self.start.saturating_add(self.hint))
                .max(self.out.len().saturating_add(headroom))
                .min(self.start.saturating_add(self.limit));
            self.out
                .reserve_exact(reserve_to.saturating_sub(self.out.len()));
        }
        self.out.extend_from_slice(bytes);
        Ok(bytes.len())
    }

    fn flush(&mut self) -> io::Result<()> {
        Ok(())
    }
}

fn validate_options(options: &PublicRequestOptions<'_>) -> Result<(), RequestConversionFailure> {
    if !options.strict || options.model.is_empty() {
        return Err(RequestConversionError::InvalidBody.into());
    }
    if options.hard_cap == 0 || options.hard_cap > SELECTED_REQUEST_MAX_BYTES {
        return Err(RequestConversionError::InvalidBody.into());
    }
    for (_, raw) in options.overrides.iter() {
        if !raw::valid_override(raw) {
            return Err(RequestConversionError::InvalidBody.into());
        }
    }
    for (_, raw) in options.overrides.defaults_iter() {
        if !raw::valid_override(raw) {
            return Err(RequestConversionError::InvalidBody.into());
        }
    }
    Ok(())
}

fn target_policy<'a>(options: &'a PublicRequestOptions<'a>) -> TargetPolicy<'a> {
    TargetPolicy {
        model: options.model,
        stream: options.stream,
        body_stream: options.body_stream,
        max_tokens_override: options.max_tokens_override,
        default_max_tokens: options.default_max_tokens,
        intent: options.intent.as_ref(),
        allow_max_effort: options.allow_max_effort,
        chat_reasoning_field: options.chat_reasoning_field,
        output_limit: options.output_limit,
        overrides: Some(options.overrides),
        removed: options.removed,
        hard_cap: options.hard_cap,
        resolved_max_tokens: None,
    }
}

/// One validated direct shape, borrowed from a view or moved from the
/// compatibility entry's one-shot view.
enum ShapeRef<'a, T> {
    Borrowed(&'a T),
    Owned(T),
}

impl<T> Deref for ShapeRef<'_, T> {
    type Target = T;

    fn deref(&self) -> &T {
        match self {
            Self::Borrowed(shape) => shape,
            Self::Owned(shape) => shape,
        }
    }
}

enum DirectBody<'a> {
    ChatResponses(ShapeRef<'a, ChatResponsesShape<'a>>),
    ChatMessages(ShapeRef<'a, ChatResponsesShape<'a>>),
    MessagesResponses(ShapeRef<'a, MessagesChatShape<'a>>),
    MessagesChat(ShapeRef<'a, MessagesChatShape<'a>>),
    ResponsesChat(ShapeRef<'a, ResponsesChatShape<'a>>),
    ResponsesMessages(ShapeRef<'a, ResponsesChatShape<'a>>),
}

impl DirectBody<'_> {
    fn outcome(&self, policy: &TargetPolicy<'_>) -> PublicRequestOutcome {
        let mut losses = RequestLosses::default();
        let mut tool_names = crate::tool_names::ToolNameMap::default();
        match self {
            Self::ChatResponses(shape) => {
                if shape.has_thinking {
                    losses.add(RequestLoss::Thinking, 1);
                }
            }
            Self::ChatMessages(shape) => {
                if shape.has_thinking {
                    losses.add(RequestLoss::Thinking, 1);
                }
                let hints = usize::from(shape.verbosity.is_some())
                    + usize::from(shape.prompt_cache_key.is_some())
                    + usize::from(shape.safety_identifier.is_some())
                    + usize::from(shape.user.is_some())
                    + usize::from(shape.metadata.is_some())
                    + usize::from(shape.service_tier.is_some())
                    + usize::from(shape.store.is_some());
                losses.set_exact(RequestLoss::HintField, hints);
                let options_loss = shape
                    .prompt_cache_options
                    .as_ref()
                    .and_then(serde_json::Value::as_object)
                    .map(serde_json::Map::len)
                    .unwrap_or(0);
                let retention_loss = usize::from(shape.prompt_cache_retention.is_some());
                losses.add(RequestLoss::PromptCacheOptions, options_loss);
                losses.add(RequestLoss::PromptCacheRetention, retention_loss);
                if options_loss != 0 || retention_loss != 0 {
                    losses.hint_field = true;
                }
            }
            Self::MessagesResponses(shape) => {
                if shape.has_thinking_text {
                    losses.add(RequestLoss::Thinking, 1);
                }
                if shape.has_sealed_thinking {
                    losses.add(RequestLoss::ThinkingSignature, 1);
                }
                losses.add(RequestLoss::ToolError, shape.tool_error_count);
                losses = losses.union(shape.source_losses);
            }
            Self::MessagesChat(shape) => {
                if shape.has_thinking_text && policy.chat_reasoning_field.is_empty() {
                    losses.add(RequestLoss::Thinking, 1);
                }
                if shape.has_sealed_thinking {
                    losses.add(RequestLoss::ThinkingSignature, 1);
                }
                losses.add(RequestLoss::ToolError, shape.tool_error_count);
                losses = losses.union(shape.source_losses);
            }
            Self::ResponsesChat(shape) => {
                if shape.has_thinking_text && policy.chat_reasoning_field.is_empty() {
                    losses.add(RequestLoss::Thinking, 1);
                }
                if shape.has_sealed_thinking {
                    losses.add(RequestLoss::ThinkingSignature, 1);
                }
                let hints = usize::from(shape.reasoning_summary.is_some())
                    + usize::from(shape.include_encrypted)
                    + usize::from(shape.client_metadata.is_some());
                losses.set_exact(RequestLoss::HintField, hints);
                let options_loss = shape
                    .prompt_cache_options
                    .as_ref()
                    .map(super::prompt_cache_options_loss_count)
                    .unwrap_or(0);
                losses.add(RequestLoss::PromptCacheOptions, options_loss);
                if options_loss != 0 {
                    losses.hint_field = true;
                }
                losses = losses.union(shape.source_losses);
                tool_names = shape.tool_names.clone();
            }
            Self::ResponsesMessages(shape) => {
                if shape.has_thinking_text {
                    losses.add(RequestLoss::Thinking, 1);
                }
                if shape.has_sealed_thinking {
                    losses.add(RequestLoss::ThinkingSignature, 1);
                }
                let hints = usize::from(shape.reasoning_summary.is_some())
                    + usize::from(shape.verbosity.is_some())
                    + usize::from(shape.prompt_cache_key.is_some())
                    + usize::from(shape.safety_identifier.is_some())
                    + usize::from(shape.user.is_some())
                    + usize::from(shape.metadata.is_some())
                    + usize::from(shape.service_tier.is_some())
                    + usize::from(shape.store.is_some())
                    + usize::from(shape.include_encrypted)
                    + usize::from(shape.client_metadata.is_some());
                losses.set_exact(RequestLoss::HintField, hints);
                let options_loss = shape
                    .prompt_cache_options
                    .as_ref()
                    .and_then(serde_json::Value::as_object)
                    .map(serde_json::Map::len)
                    .unwrap_or(0);
                let retention_loss = usize::from(shape.prompt_cache_retention.is_some());
                losses.add(RequestLoss::PromptCacheOptions, options_loss);
                losses.add(RequestLoss::PromptCacheRetention, retention_loss);
                if options_loss != 0 || retention_loss != 0 {
                    losses.hint_field = true;
                }
                losses = losses.union(shape.source_losses);
                tool_names = shape.tool_names.clone();
            }
        }
        PublicRequestOutcome {
            direct: true,
            dropped_hints: losses.hint_field,
            losses,
            tool_names,
            unknown_fields: Vec::new(),
        }
    }

    fn write(
        &self,
        out: &mut impl Write,
        snapshot: &RequestSnapshot<'_>,
        policy: &TargetPolicy<'_>,
    ) -> Option<()> {
        match self {
            Self::ChatResponses(shape) => write_chat_responses(out, snapshot, policy, shape),
            Self::ChatMessages(shape) => write_chat_messages(out, snapshot, policy, shape),
            Self::MessagesResponses(shape) => {
                write_messages_responses(out, snapshot, policy, shape)
            }
            Self::MessagesChat(shape) => {
                write_messages_chat(out, snapshot, policy, &RequestNumbers::exact(), shape)
            }
            Self::ResponsesChat(shape) => write_responses_chat(out, policy, shape),
            Self::ResponsesMessages(shape) => {
                write_responses_messages(out, snapshot, policy, shape)
            }
        }
    }
}

fn try_direct<'a>(
    source: Protocol,
    target: Protocol,
    snapshot: &'a RequestSnapshot<'_>,
    options: &'a PublicRequestOptions<'_>,
) -> Option<Result<(DirectBody<'a>, TargetPolicy<'a>), RequestConversionFailure>> {
    if !options.carry.is_empty() {
        return None;
    }
    let mut policy = target_policy(options);
    let (body, source_limit) = match (source, target) {
        (Protocol::OpenAiChat, Protocol::OpenAiResponses) => {
            let shape = validate_chat_responses(snapshot, true)?;
            let limit = shape.max_tokens;
            (DirectBody::ChatResponses(ShapeRef::Owned(shape)), limit)
        }
        (Protocol::OpenAiChat, Protocol::AnthropicMessages) => {
            let shape = validate_chat_responses(snapshot, true)?;
            let limit = shape.max_tokens;
            (DirectBody::ChatMessages(ShapeRef::Owned(shape)), limit)
        }
        (Protocol::AnthropicMessages, Protocol::OpenAiResponses) => {
            let mut shape = validate_messages_chat(snapshot, true)?;
            if shape.needs_tool_aliases {
                return None;
            }
            if options.removed.contains(&"safety_identifier") {
                shape.safety_identifier = None;
            }
            let limit = Some(shape.max_tokens);
            (DirectBody::MessagesResponses(ShapeRef::Owned(shape)), limit)
        }
        (Protocol::AnthropicMessages, Protocol::OpenAiChat) => {
            let mut shape = validate_messages_chat(snapshot, true)?;
            if shape.needs_tool_aliases {
                return None;
            }
            if options.removed.contains(&"safety_identifier") {
                shape.safety_identifier = None;
            }
            if shape.has_thinking_text
                && matches!(
                    policy.chat_reasoning_field,
                    "role" | "content" | "tool_calls"
                )
            {
                return None;
            }
            let limit = Some(shape.max_tokens);
            (DirectBody::MessagesChat(ShapeRef::Owned(shape)), limit)
        }
        (Protocol::OpenAiResponses, Protocol::AnthropicMessages) => {
            let shape = validate_responses_chat(snapshot, true)?;
            let limit = shape.max_tokens;
            (DirectBody::ResponsesMessages(ShapeRef::Owned(shape)), limit)
        }
        (Protocol::OpenAiResponses, Protocol::OpenAiChat) => {
            let shape = validate_responses_chat(snapshot, true)?;
            if shape.has_thinking_text
                && matches!(
                    policy.chat_reasoning_field,
                    "role" | "content" | "tool_calls"
                )
            {
                return None;
            }
            let limit = shape.max_tokens;
            (DirectBody::ResponsesChat(ShapeRef::Owned(shape)), limit)
        }
        _ => return None,
    };
    if let Err(error) = apply_target_policy(target, source_limit, &mut policy) {
        return Some(Err(error.into()));
    }
    Some(Ok((body, policy)))
}

/// The effective target body can gain top-level fields from public overrides
/// and defaults after the source alias map was built. A literal tool name or
/// named choice introduced there must not collide with a generated long-name
/// alias, or the upstream cannot tell which source identity was called.
/// The check is skipped for requests with no alias map and inspects only the
/// fields that overrides/defaults actually replaced.
fn check_public_override_tool_collisions(
    target: Protocol,
    ir: &RequestIr,
    body: &serde_json::Value,
    options: &PublicRequestOptions<'_>,
) -> Result<(), AdapterError> {
    if ir.tool_names.is_empty() {
        return Ok(());
    }
    let field_replaced = |key: &str, source_present: bool| {
        options.overrides.get(key).is_some()
            || (!source_present
                && !options.removed.contains(&key)
                && options.overrides.get_default(key).is_some())
    };
    let tools_replaced = field_replaced("tools", !ir.tools.is_empty());
    let choice_replaced = field_replaced("tool_choice", ir.tool_choice.is_some());
    let messages_replaced = options.overrides.get("messages").is_some();
    let input_replaced = options.overrides.get("input").is_some();
    if !tools_replaced && !choice_replaced && !messages_replaced && !input_replaced {
        return Ok(());
    }
    fn response_name(value: &serde_json::Value) -> Option<&str> {
        let namespace_empty = value
            .get("namespace")
            .and_then(serde_json::Value::as_str)
            .is_none_or(str::is_empty);
        if namespace_empty {
            value.get("name").and_then(serde_json::Value::as_str)
        } else {
            None
        }
    }
    let collides = |name: &str| ir.tool_names.restore_plain(name).is_some();
    if tools_replaced {
        if let Some(tools) = body.get("tools").and_then(serde_json::Value::as_array) {
            for tool in tools {
                let nested = tool
                    .get("function")
                    .and_then(|function| function.get("name"))
                    .and_then(serde_json::Value::as_str);
                let flat = (tool.get("type").and_then(serde_json::Value::as_str)
                    != Some("namespace"))
                .then(|| response_name(tool))
                .flatten();
                let name = match target {
                    Protocol::OpenAiChat => nested.or(flat),
                    Protocol::OpenAiResponses => flat.or(nested),
                    _ => None,
                };
                if name.is_some_and(collides) {
                    return Err(messages_tool_name_collision());
                }
            }
        }
    }
    if choice_replaced {
        if let Some(choice) = body.get("tool_choice") {
            let nested = choice
                .get("function")
                .and_then(|function| function.get("name"))
                .and_then(serde_json::Value::as_str);
            let flat = response_name(choice);
            let name = match target {
                Protocol::OpenAiChat => nested.or(flat),
                Protocol::OpenAiResponses => flat.or(nested),
                _ => None,
            };
            if name.is_some_and(collides) {
                return Err(messages_tool_name_collision());
            }
        }
    }
    if target == Protocol::OpenAiChat && messages_replaced {
        if let Some(messages) = body.get("messages").and_then(serde_json::Value::as_array) {
            for message in messages {
                let Some(calls) = message
                    .get("tool_calls")
                    .and_then(serde_json::Value::as_array)
                else {
                    continue;
                };
                for call in calls {
                    let name = call
                        .get("function")
                        .and_then(|function| function.get("name"))
                        .and_then(serde_json::Value::as_str);
                    if name.is_some_and(collides) {
                        return Err(messages_tool_name_collision());
                    }
                }
            }
        }
    }
    if target == Protocol::OpenAiResponses && input_replaced {
        if let Some(input) = body.get("input").and_then(serde_json::Value::as_array) {
            for item in input {
                let kind = item.get("type").and_then(serde_json::Value::as_str);
                if !matches!(kind, Some("function_call" | "custom_tool_call")) {
                    continue;
                }
                let name = response_name(item);
                if name.is_some_and(collides) {
                    return Err(messages_tool_name_collision());
                }
            }
        }
    }
    Ok(())
}

fn prepare_canonical(
    source: Protocol,
    target: Protocol,
    state: &CanonicalState,
    numbers: &RequestNumbers,
    options: &PublicRequestOptions<'_>,
) -> Result<(serde_json::Value, RequestLosses, PublicRequestOutcome), RequestConversionFailure> {
    check_original_image_admission(source, target, state.strict_image_error.as_ref())?;
    if source != Protocol::Gemini && options.body_stream != options.stream {
        return Err(RequestConversionError::StreamChanged.into());
    }
    let mut ir = Cow::Borrowed(&state.ir);
    if ir.stream != options.stream || ir.reasoning != options.intent {
        let ir = ir.to_mut();
        ir.stream = options.stream;
        ir.reasoning = options.intent.clone();
    }
    if options.removed.contains(&"safety_identifier") {
        ir.to_mut().safety_identifier = None;
    }
    let mut restore_losses = state.losses;
    if !options.carry.is_empty() {
        restore_carry(ir.to_mut(), options.carry, &mut restore_losses)?;
    }
    let failure = |error| RequestConversionFailure {
        error,
        restore_losses,
    };
    if source == Protocol::AnthropicMessages
        && matches!(target, Protocol::OpenAiChat | Protocol::OpenAiResponses)
        && messages_tool_names_need_alias(&ir)
    {
        apply_messages_tool_name_aliases(ir.to_mut())
            .map_err(RequestConversionError::from_adapter)
            .map_err(failure)?;
    }
    let policy = target_policy(options);
    let resolved = resolve_target_max_tokens(target, ir.max_tokens, &policy)
        .map_err(failure)?
        .unwrap_or_else(|| options.max_tokens_override.or(ir.max_tokens));
    if ir.max_tokens != resolved {
        ir.to_mut().max_tokens = resolved;
    }
    let encode = EncodeOptions {
        chat_reasoning_field: options.chat_reasoning_field,
        allow_max_effort: options.allow_max_effort,
        default_max_tokens: options.default_max_tokens,
    };
    let body = encode_request_value_with_removed(
        target,
        &ir,
        options.model,
        options.overrides,
        options.removed,
        &encode,
        numbers,
    )
    .map_err(|error| RequestConversionFailure {
        error: RequestConversionError::from_adapter(error),
        restore_losses,
    })?;
    if source == Protocol::AnthropicMessages
        && matches!(target, Protocol::OpenAiChat | Protocol::OpenAiResponses)
    {
        check_public_override_tool_collisions(target, &ir, &body, options)
            .map_err(RequestConversionError::from_adapter)
            .map_err(failure)?;
    }
    // These two targets carry the limit inside an object that the overlay can
    // replace or remove wholesale. Look at the finalized object, not the IR.
    let nested_max = match target {
        Protocol::Gemini => body
            .get("generationConfig")
            .and_then(|v| v.get("maxOutputTokens")),
        Protocol::Ollama => body.get("options").and_then(|v| v.get("num_predict")),
        _ => None,
    };
    if let Some(value) = nested_max {
        if let Some(value) = value.as_i64() {
            validate_target_max(Some(value), options.output_limit).map_err(failure)?;
        } else if options.output_limit.is_some() {
            return Err(failure(RequestConversionError::InvalidBody));
        }
    }
    let losses = completed_request_losses(target, &ir, &encode, restore_losses);
    Ok((
        body,
        restore_losses,
        PublicRequestOutcome {
            direct: false,
            dropped_hints: losses.hint_field,
            losses,
            tool_names: ir.tool_names.clone(),
            unknown_fields: ir.unknown_fields.clone(),
        },
    ))
}

enum CanonicalSource<'a> {
    Borrowed(&'a CanonicalState),
    Owned(Box<CanonicalState>),
}

struct DirectPlan<'a> {
    body: DirectBody<'a>,
    snapshot: &'a RequestSnapshot<'a>,
    policy: TargetPolicy<'a>,
}

/// A resolved, immutable request with an exact encoded byte count. The plan
/// retains borrowed source spans on direct lanes and a canonical JSON tree
/// otherwise. It does not retain a serialized copy of the target body.
pub struct PublicRequestPlan<'a> {
    body: PlannedBody<'a>,
    bytes: usize,
    outcome: PublicRequestOutcome,
}

// Keep the direct plan inline: boxing it would add one allocation per request.
#[allow(clippy::large_enum_variant)]
enum PlannedBody<'a> {
    Direct(DirectPlan<'a>),
    Canonical {
        value: serde_json::Value,
        numbers: RequestNumbers,
        restore_losses: RequestLosses,
    },
}

#[derive(Default)]
struct CountOutput(usize);

impl Write for CountOutput {
    fn write(&mut self, bytes: &[u8]) -> io::Result<usize> {
        self.0 = self
            .0
            .checked_add(bytes.len())
            .ok_or_else(|| io::Error::other("request size overflow"))?;
        Ok(bytes.len())
    }

    fn flush(&mut self) -> io::Result<()> {
        Ok(())
    }
}

impl PublicRequestPlan<'_> {
    /// Exact bytes this plan will append, excluding any caller prefix.
    pub fn output_bound(&self) -> usize {
        self.bytes
    }

    /// Append this exact plan under `hard_cap`, preserving the prefix on error.
    /// A cap below the reported bound fails before reserving output memory.
    pub fn encode_into(
        &self,
        out: &mut Vec<u8>,
        hard_cap: usize,
    ) -> Result<PublicRequestOutcome, RequestConversionFailure> {
        let restore_losses = match &self.body {
            PlannedBody::Canonical { restore_losses, .. } => *restore_losses,
            PlannedBody::Direct(..) => RequestLosses::default(),
        };
        if self.bytes > hard_cap {
            return Err(RequestConversionFailure {
                error: RequestConversionError::TooLarge,
                restore_losses,
            });
        }
        let start = out.len();
        let mut output = PublicOutput::new(out, self.bytes, self.bytes);
        let ok = match &self.body {
            PlannedBody::Direct(plan) => plan
                .body
                .write(&mut output, plan.snapshot, &plan.policy)
                .is_some(),
            PlannedBody::Canonical { value, numbers, .. } => {
                write_request_value(&mut output, value, numbers).is_ok()
            }
        };
        if !ok || output.appended() != self.bytes {
            out.truncate(start);
            return Err(RequestConversionFailure {
                error: RequestConversionError::InvalidBody,
                restore_losses,
            });
        }
        Ok(self.outcome.clone())
    }
}

fn count_value(
    value: &serde_json::Value,
    numbers: &RequestNumbers,
    options: &PublicRequestOptions<'_>,
    restore_losses: RequestLosses,
) -> Result<usize, RequestConversionFailure> {
    let mut count = CountOutput::default();
    write_request_value(&mut count, value, numbers).map_err(|_| RequestConversionFailure {
        error: RequestConversionError::InvalidBody,
        restore_losses,
    })?;
    if count.0 > options.hard_cap {
        return Err(RequestConversionFailure {
            error: RequestConversionError::TooLarge,
            restore_losses,
        });
    }
    Ok(count.0)
}

fn plan_canonical<'a>(
    source: Protocol,
    target: Protocol,
    canonical: CanonicalSource<'a>,
    options: &'a PublicRequestOptions<'a>,
) -> Result<PublicRequestPlan<'a>, RequestConversionFailure> {
    let (value, restore_losses, outcome, numbers) = match canonical {
        CanonicalSource::Borrowed(state) => {
            // Overlays and opaque argument strings can intern more numbers
            // during encoding. Never grow the view's source table on a retry.
            let numbers = state.numbers.clone();
            let (value, restore, outcome) =
                prepare_canonical(source, target, state, &numbers, options)?;
            (value, restore, outcome, numbers)
        }
        CanonicalSource::Owned(state) => {
            let (value, restore, outcome) =
                prepare_canonical(source, target, &state, &state.numbers, options)?;
            (value, restore, outcome, state.numbers)
        }
    };
    let bytes = count_value(&value, &numbers, options, restore_losses)?;
    Ok(PublicRequestPlan {
        body: PlannedBody::Canonical {
            value,
            numbers,
            restore_losses,
        },
        bytes,
        outcome,
    })
}

fn plan_direct<'a>(
    body: DirectBody<'a>,
    snapshot: &'a RequestSnapshot<'a>,
    policy: TargetPolicy<'a>,
    options: &PublicRequestOptions<'_>,
) -> Result<Option<PublicRequestPlan<'a>>, RequestConversionFailure> {
    let mut count = CountOutput::default();
    if body.write(&mut count, snapshot, &policy).is_none() || count.0 > options.hard_cap {
        return Ok(None);
    }
    let outcome = body.outcome(&policy);
    Ok(Some(PublicRequestPlan {
        body: PlannedBody::Direct(DirectPlan {
            body,
            snapshot,
            policy,
        }),
        bytes: count.0,
        outcome,
    }))
}

pub(super) fn prepare_view<'a>(
    view: &'a RequestView<'a>,
    target: Protocol,
    options: &'a PublicRequestOptions<'a>,
) -> Result<PublicRequestPlan<'a>, RequestConversionFailure> {
    validate_options(options)?;
    let reasoning_collision = matches!(
        options.chat_reasoning_field,
        "role" | "content" | "tool_calls"
    );
    let direct = match (&view.body, target) {
        (ViewBody::Chat(shape), Protocol::OpenAiResponses) => Some((
            DirectBody::ChatResponses(ShapeRef::Borrowed(shape)),
            shape.max_tokens,
        )),
        (ViewBody::Chat(shape), Protocol::AnthropicMessages) => Some((
            DirectBody::ChatMessages(ShapeRef::Borrowed(shape)),
            shape.max_tokens,
        )),
        (ViewBody::Messages(shape), Protocol::OpenAiResponses) if !shape.needs_tool_aliases => {
            Some((
                DirectBody::MessagesResponses(ShapeRef::Borrowed(shape)),
                Some(shape.max_tokens),
            ))
        }
        (ViewBody::Messages(shape), Protocol::OpenAiChat)
            if !shape.needs_tool_aliases && (!reasoning_collision || !shape.has_thinking_text) =>
        {
            Some((
                DirectBody::MessagesChat(ShapeRef::Borrowed(shape)),
                Some(shape.max_tokens),
            ))
        }
        (ViewBody::Responses(shape), Protocol::AnthropicMessages) => Some((
            DirectBody::ResponsesMessages(ShapeRef::Borrowed(shape)),
            shape.max_tokens,
        )),
        (ViewBody::Responses(shape), Protocol::OpenAiChat)
            if !reasoning_collision || !shape.has_thinking_text =>
        {
            Some((
                DirectBody::ResponsesChat(ShapeRef::Borrowed(shape)),
                shape.max_tokens,
            ))
        }
        _ => None,
    };
    if options.carry.is_empty() {
        if let Some((body, source_limit)) = direct {
            let mut policy = target_policy(options);
            apply_target_policy(target, source_limit, &mut policy)?;
            if let Some(plan) = plan_direct(body, view.snapshot(), policy, options)? {
                return Ok(plan);
            }
        }
    }
    plan_canonical(
        view.source(),
        target,
        CanonicalSource::Borrowed(view.canonical()?),
        options,
    )
}

/// Resolve a target request from an already validated [`RequestView`] and
/// measure its encoded size without allocating a full serialized output
/// buffer. The view is not rescanned and the canonical source decoder is not
/// restarted. `options.hard_cap` applies; a narrower direct spelling that
/// exceeds it falls back to the canonical encoder, which compacts raw JSON.
pub fn prepare_public_request<'a>(
    source: Protocol,
    target: Protocol,
    snapshot: &'a RequestSnapshot<'a>,
    options: &'a PublicRequestOptions<'a>,
) -> Result<PublicRequestPlan<'a>, RequestConversionFailure> {
    validate_options(options)?;
    if let Some(direct) = try_direct(source, target, snapshot, options) {
        let (body, policy) = direct?;
        if let Some(plan) = plan_direct(body, snapshot, policy, options)? {
            return Ok(plan);
        }
    }
    let state = decode_canonical(source, snapshot, options.stream)?;
    plan_canonical(source, target, CanonicalSource::Owned(state), options)
}

/// Append a complete request under `options.hard_cap`, preserving any prefix
/// on failure. This is the one-pass alternative to [`prepare_public_request`].
/// `direct` distinguishes the borrowed lanes from the canonical fallback.
pub fn encode_public_request(
    source: Protocol,
    target: Protocol,
    snapshot: &RequestSnapshot<'_>,
    options: &PublicRequestOptions<'_>,
    out: &mut Vec<u8>,
) -> Result<PublicRequestOutcome, RequestConversionFailure> {
    validate_options(options)?;
    let start = out.len();
    if let Some(direct) = try_direct(source, target, snapshot, options) {
        let (body, policy) = direct?;
        let mut output = PublicOutput::new(out, options.hard_cap, snapshot.body_len());
        if body.write(&mut output, snapshot, &policy).is_some() {
            return Ok(body.outcome(&policy));
        }
        out.truncate(start);
    }
    let state = decode_canonical(source, snapshot, options.stream)?;
    let numbers = &state.numbers;
    let (value, restore_losses, outcome) =
        prepare_canonical(source, target, &state, numbers, options)?;
    let mut output = PublicOutput::new(out, options.hard_cap, snapshot.body_len());
    if let Err(error) = write_request_value(&mut output, &value, numbers) {
        out.truncate(start);
        return Err(RequestConversionFailure {
            error: if error.is_io() {
                RequestConversionError::TooLarge
            } else {
                RequestConversionError::InvalidBody
            },
            restore_losses,
        });
    }
    Ok(outcome)
}
