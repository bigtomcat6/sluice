// SPDX-License-Identifier: Apache-2.0
//! One validated, target-independent view of an inbound conversation request.
//!
//! [`RequestView::build`] validates the source exactly once. The fast path for
//! the three agent-shaped conversation protocols runs the same borrowed
//! validators the direct target writers use and keeps their compact message
//! spans. Other accepted source shapes use one canonical decode that both
//! enforces admission and retains exact numbers. A borrowed shape that needs
//! canonical encoding for a target decodes lazily, at most once per view.
//!
//! The view is independent of a target, options, model and stream policy. All
//! of those belong to a [`super::PublicRequestPlan`], so one view serves several
//! targets and override sets without rescanning the request.

use std::borrow::Cow;
use std::cell::OnceCell;

use crate::cross_request::{
    decode_request_with, validate_chat_responses, validate_messages_chat, validate_responses_chat,
    MessagesBlockKind, OpenAiUserPart, RequestConversionError, RequestConversionFailure,
    RequestFields, RequestIr, RequestLosses, RequestNumbers, RequestPart, ResponsesChatItem,
};
use crate::snapshot::RequestSnapshot;
use crate::Protocol;

use super::raw;

/// One image or reasoning-history part, in source wire order. These views
/// describe inbound history, not authorization to disclose it to a target.
pub enum BorrowedRequestPart<'a> {
    Image(BorrowedRequestImage<'a>),
    Thinking(BorrowedRequestThinking<'a>),
}

/// The source image. Either `url` is set or `media_type` and `data` (bare
/// base64) are set. Unescaped strings borrow the original request bytes.
pub struct BorrowedRequestImage<'a> {
    pub origin: Protocol,
    pub media_type: Cow<'a, str>,
    pub data: Cow<'a, str>,
    pub url: Cow<'a, str>,
    pub detail: Cow<'a, str>,
}

/// Source reasoning history, including sealed material. Text with JSON
/// escapes or text joined from several Responses entries may need ownership.
pub struct BorrowedRequestThinking<'a> {
    /// `None` for Ollama, which does not attach provider replay metadata.
    pub origin: Option<Protocol>,
    pub text: Cow<'a, str>,
    pub id: Cow<'a, str>,
    pub signature: Cow<'a, str>,
    pub opaque: Cow<'a, str>,
}

/// The validated body behind a [`RequestView`].
pub(super) enum ViewBody<'a> {
    /// Chat source accepted by the borrowed Chat -> Responses validator.
    Chat(crate::cross_request::ChatResponsesShape<'a>),
    /// Messages source accepted by the borrowed Messages -> Chat validator.
    Messages(crate::cross_request::MessagesChatShape<'a>),
    /// Responses source accepted by the borrowed Responses -> Chat validator.
    Responses(crate::cross_request::ResponsesChatShape<'a>),
    /// A source shape outside the borrowed validators, decoded exactly once.
    Canonical,
}

pub(super) struct CanonicalState {
    pub(super) ir: RequestIr,
    pub(super) numbers: RequestNumbers,
    pub(super) losses: RequestLosses,
    pub(super) strict_image_error: Option<crate::adapter::AdapterError>,
}

/// A once-validated inbound request. Plans borrow this view; inspection reads
/// the compact parts stored during construction.
pub struct RequestView<'a> {
    source: Protocol,
    snapshot: &'a RequestSnapshot<'a>,
    body_stream: bool,
    pub(super) body: ViewBody<'a>,
    parts: Vec<BorrowedRequestPart<'a>>,
    canonical: OnceCell<Result<Box<CanonicalState>, RequestConversionFailure>>,
}

impl<'a> RequestView<'a> {
    /// Validate `snapshot` as a `source` request exactly once.
    ///
    /// The borrowed fast path covers the three agent-shaped conversation
    /// sources in the shapes their direct writers can forward. Any other
    /// canonical source shape is accepted through the canonical selected
    /// decoder, so this constructor never accepts a request the canonical
    /// converter refuses and never rejects a request it accepts. Target
    /// writability is decided later by [`Self::prepare`], not here.
    pub fn build(
        source: Protocol,
        snapshot: &'a RequestSnapshot<'a>,
    ) -> Result<Self, RequestConversionFailure> {
        let body_stream = snapshot
            .raw_field("stream")
            .is_some_and(|raw| raw == "true")
            || (snapshot.raw_field("stream").is_none() && source.default_stream());
        let mut parts = Vec::new();
        let body = match source {
            Protocol::OpenAiChat => match validate_chat_responses(snapshot, true) {
                Some(shape) => {
                    collect_chat_parts(&shape, &mut parts);
                    ViewBody::Chat(shape)
                }
                None => ViewBody::Canonical,
            },
            Protocol::AnthropicMessages => match validate_messages_chat(snapshot, true) {
                Some(shape) => {
                    collect_messages_parts(&shape, &mut parts);
                    ViewBody::Messages(shape)
                }
                None => ViewBody::Canonical,
            },
            Protocol::OpenAiResponses => match validate_responses_chat(snapshot, true) {
                Some(shape) => {
                    collect_responses_parts(&shape, &mut parts);
                    ViewBody::Responses(shape)
                }
                None => ViewBody::Canonical,
            },
            Protocol::Gemini | Protocol::Ollama => ViewBody::Canonical,
        };
        let canonical = if matches!(body, ViewBody::Canonical) {
            let state = decode_canonical(source, snapshot, body_stream)?;
            collect_ir_parts(source, &state.ir, &mut parts);
            OnceCell::from(Ok(state))
        } else {
            OnceCell::new()
        };
        Ok(Self {
            source,
            snapshot,
            body_stream,
            body,
            parts,
            canonical,
        })
    }

    /// The wire protocol of the source request.
    pub fn source(&self) -> Protocol {
        self.source
    }

    /// Images and reasoning history in source wire order. Escaped strings and
    /// the canonical fallback may own their decoded form; every other span
    /// borrows from the admitted request body.
    pub fn parts(&self) -> &[BorrowedRequestPart<'a>] {
        &self.parts
    }

    /// The body's own stream flag, validated by the snapshot. Target policy is
    /// frozen later in [`Self::prepare`].
    pub fn body_stream(&self) -> bool {
        self.body_stream
    }

    pub(super) fn snapshot(&self) -> &'a RequestSnapshot<'a> {
        self.snapshot
    }

    pub(super) fn canonical(&self) -> Result<&CanonicalState, RequestConversionFailure> {
        self.canonical
            .get_or_init(|| decode_canonical(self.source, self.snapshot, self.body_stream))
            .as_deref()
            .map_err(Clone::clone)
    }

    /// Build one immutable target plan from this view. The source is not
    /// rescanned and the canonical decoder is not restarted. The returned plan
    /// borrows this view's validated spans.
    pub fn prepare<'p>(
        &'p self,
        target: Protocol,
        options: &'p super::PublicRequestOptions<'p>,
    ) -> Result<super::PublicRequestPlan<'p>, RequestConversionFailure>
    where
        'a: 'p,
    {
        super::prepare_view(self, target, options)
    }
}

pub(super) fn decode_canonical(
    source: Protocol,
    snapshot: &RequestSnapshot<'_>,
    stream: bool,
) -> Result<Box<CanonicalState>, RequestConversionFailure> {
    let mut numbers = RequestNumbers::exact_admitted();
    let fields = RequestFields {
        snapshot,
        numbers: &numbers,
    };
    let mut losses = RequestLosses::default();
    let (ir, strict_image_error) = decode_request_with(source, &fields, stream, true, &mut losses)
        .map_err(RequestConversionError::from_adapter)?;
    // Embedded argument strings are opaque at admission; keep the exact
    // target encoder's historical behavior if it later needs to decode one.
    numbers.admit_source = false;
    Ok(Box::new(CanonicalState {
        ir,
        numbers,
        losses,
        strict_image_error,
    }))
}

fn thinking<'a>(
    origin: Option<Protocol>,
    text: Cow<'a, str>,
    id: Cow<'a, str>,
    signature: Cow<'a, str>,
    opaque: Cow<'a, str>,
) -> BorrowedRequestPart<'a> {
    BorrowedRequestPart::Thinking(BorrowedRequestThinking {
        origin,
        text,
        id,
        signature,
        opaque,
    })
}

fn empty_string() -> Cow<'static, str> {
    Cow::Borrowed("")
}

fn collect_chat_parts<'a>(
    shape: &crate::cross_request::ChatResponsesShape<'a>,
    parts: &mut Vec<BorrowedRequestPart<'a>>,
) {
    for message in &shape.messages {
        if let Some(raw) = message.thinking {
            if let Some(text) = raw::string(raw) {
                parts.push(thinking(
                    Some(Protocol::OpenAiChat),
                    text,
                    empty_string(),
                    empty_string(),
                    empty_string(),
                ));
            }
        }
        if message.role != crate::cross_request::ChatMessageRole::User {
            continue;
        }
        let start = message.parts_start as usize;
        let end = start + message.parts_len as usize;
        for part in &shape.user_parts[start..end] {
            if let OpenAiUserPart::Image(image) = part {
                parts.push(BorrowedRequestPart::Image(BorrowedRequestImage {
                    origin: Protocol::OpenAiChat,
                    media_type: Cow::Borrowed(image.media_type),
                    data: Cow::Borrowed(image.data),
                    url: Cow::Borrowed(image.url),
                    detail: Cow::Borrowed(image.detail),
                }));
            }
        }
    }
}

fn collect_messages_parts<'a>(
    shape: &crate::cross_request::MessagesChatShape<'a>,
    parts: &mut Vec<BorrowedRequestPart<'a>>,
) {
    for block in &shape.blocks {
        match block.kind {
            MessagesBlockKind::Image { source, media_type } => {
                let mut image = BorrowedRequestImage {
                    origin: Protocol::AnthropicMessages,
                    media_type: empty_string(),
                    data: empty_string(),
                    url: empty_string(),
                    detail: empty_string(),
                };
                match media_type {
                    Some(media_type) => {
                        image.media_type = Cow::Borrowed(media_type);
                        image.data = Cow::Borrowed(source);
                    }
                    None => image.url = Cow::Borrowed(source),
                }
                parts.push(BorrowedRequestPart::Image(image));
            }
            MessagesBlockKind::Thinking {
                text,
                signature,
                opaque,
                ..
            } => {
                let text = text.and_then(raw::string).unwrap_or_default();
                let signature = signature.and_then(raw::string).unwrap_or_default();
                let opaque = opaque.and_then(raw::string).unwrap_or_default();
                parts.push(thinking(
                    Some(Protocol::AnthropicMessages),
                    text,
                    empty_string(),
                    signature,
                    opaque,
                ));
            }
            _ => {}
        }
    }
}

fn collect_responses_parts<'a>(
    shape: &crate::cross_request::ResponsesChatShape<'a>,
    parts: &mut Vec<BorrowedRequestPart<'a>>,
) {
    for item in &shape.items {
        match item {
            ResponsesChatItem::Thinking {
                text, id, opaque, ..
            } => {
                let text = match text {
                    Some(Cow::Borrowed(raw)) => {
                        Cow::Owned(raw::string(raw).unwrap_or_default().into_owned())
                    }
                    Some(Cow::Owned(raw)) => Cow::Owned(raw.clone()),
                    None => empty_string(),
                };
                let id = id
                    .and_then(raw::string)
                    .map(|value| Cow::Owned(value.into_owned()))
                    .unwrap_or_default();
                let opaque = opaque
                    .and_then(raw::string)
                    .map(|value| Cow::Owned(value.into_owned()))
                    .unwrap_or_default();
                parts.push(thinking(
                    Some(Protocol::OpenAiResponses),
                    text,
                    id,
                    empty_string(),
                    opaque,
                ));
            }
            ResponsesChatItem::User(_, range) => {
                for part in &shape.user_parts[range.clone()] {
                    if let OpenAiUserPart::Image(image) = part {
                        parts.push(BorrowedRequestPart::Image(BorrowedRequestImage {
                            origin: Protocol::OpenAiResponses,
                            media_type: Cow::Borrowed(image.media_type),
                            data: Cow::Borrowed(image.data),
                            url: Cow::Borrowed(image.url),
                            detail: Cow::Borrowed(image.detail),
                        }));
                    }
                }
            }
            _ => {}
        }
    }
}

fn collect_ir_parts<'a>(
    source: Protocol,
    ir: &RequestIr,
    parts: &mut Vec<BorrowedRequestPart<'a>>,
) {
    for message in &ir.messages {
        for part in &message.parts {
            match part {
                RequestPart::Image(image) => {
                    parts.push(BorrowedRequestPart::Image(BorrowedRequestImage {
                        origin: source,
                        media_type: Cow::Owned(image.media_type.clone()),
                        data: Cow::Owned(image.data.clone()),
                        url: Cow::Owned(image.url.clone()),
                        detail: Cow::Owned(image.detail.clone()),
                    }));
                }
                RequestPart::Thinking(history) => {
                    parts.push(thinking(
                        history.origin,
                        Cow::Owned(history.text.clone()),
                        Cow::Owned(history.id.clone()),
                        Cow::Owned(history.signature.clone()),
                        Cow::Owned(history.opaque.clone()),
                    ));
                }
                _ => {}
            }
        }
    }
}

/// Validate the source request once, then return its images and reasoning
/// history in wire order. This is the allocating convenience wrapper around
/// [`RequestView::build`]; callers that prepare one or more target plans should
/// keep the view and use [`RequestView::parts`] instead.
pub fn inspect_public_request<'a>(
    source: Protocol,
    snapshot: &'a RequestSnapshot<'_>,
) -> Result<Vec<BorrowedRequestPart<'a>>, RequestConversionFailure> {
    Ok(RequestView::build(source, snapshot)?.parts)
}
