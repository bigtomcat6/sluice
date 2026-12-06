//! Request translation between the four decision wires.

use crate::json::{JsonDoc, JsonError, Node, NodeKind, Out};
use crate::model::{CodecError, Protocol, TargetRoute, TranslatedRequest};

const OPENAI_REQUEST_FIELDS: &[&str] = &[
    "model",
    "input",
    "questions",
    "prompt_cache_key",
    "prompt_cache_options",
    "safety_identifier",
];

/// Response usage members the OpenAI Decisions create reference marks required.
/// A cross-wire reply to this client can only exist when the selected upstream
/// response schema can express every one of them; a missing member may never be
/// guessed, derived from other counters, or filled with zero.
fn openai_usage_gaps(upstream: Protocol) -> &'static [&'static str] {
    match upstream {
        Protocol::OpenAiDecisions => &[],
        Protocol::SystemOne => &[
            "total_tokens",
            "input_tokens_details.cached_tokens",
            "input_tokens_details.cache_write_tokens",
            "output_tokens_details.reasoning_tokens",
        ],
        // Gemini exposes input, output, total, cached and thought counters. Its
        // documented response has no cache-write counter.
        Protocol::GeminiDecisions => &["input_tokens_details.cache_write_tokens"],
        Protocol::OpenRouterDecisions => &[
            "total_tokens",
            "input_tokens_details.cache_write_tokens",
            "output_tokens_details.reasoning_tokens",
        ],
    }
}

fn reject_incompatible_openai_usage(source: Protocol, target: Protocol) -> Result<(), CodecError> {
    if source != Protocol::OpenAiDecisions {
        return Ok(());
    }
    let gaps = openai_usage_gaps(target);
    if gaps.is_empty() {
        return Ok(());
    }
    Err(CodecError::unsupported().explain(format!(
        "openai-decisions requires response usage fields the selected {} response cannot express: {}; the request was rejected before any upstream send",
        target.id(),
        gaps.join(", ")
    )))
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub(crate) enum QuestionKind {
    Binary,
    Choice,
    Score,
    Box,
}

#[derive(Debug, Clone)]
struct PortableRequest {
    evidence: Evidence,
    questions: Vec<Question>,
}

#[derive(Debug, Clone)]
enum Evidence {
    Text(String),
    /// An opaque object copied byte-for-byte from the source.
    Object(Vec<u8>),
    /// An opaque array; never guessed to be media, history or plain JSON.
    Array,
    Image(ImageValue),
}

#[derive(Debug, Clone)]
struct ImageValue {
    format: ImageFormat,
    base64: String,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
enum ImageFormat {
    Png,
    Jpeg,
}

impl ImageFormat {
    fn asset_name(self) -> &'static str {
        match self {
            ImageFormat::Png => "png",
            ImageFormat::Jpeg => "jpg",
        }
    }

    fn mime(self) -> &'static str {
        match self {
            ImageFormat::Png => "image/png",
            ImageFormat::Jpeg => "image/jpeg",
        }
    }
}

#[derive(Debug, Clone)]
struct Question {
    /// One-based source ordinal, used for diagnostics. Never a client or
    /// configured label, so an overlay cannot leak private text this way.
    ordinal: usize,
    name: String,
    kind: QuestionKind,
    instructions: Option<Instructions>,
    binary: BinaryCriteria,
    choices: Vec<ChoiceOption>,
    score: Vec<ScoreEntry>,
}

#[derive(Debug, Clone)]
enum Instructions {
    Text(String),
    Raw(Vec<u8>),
}

#[derive(Debug, Clone, Default)]
struct BinaryCriteria {
    true_value: Option<CriterionValue>,
    false_value: Option<CriterionValue>,
}

impl BinaryCriteria {
    fn is_empty(&self) -> bool {
        self.true_value.is_none() && self.false_value.is_none()
    }
}

#[derive(Debug, Clone)]
enum CriterionValue {
    Text(String),
    Raw(Vec<u8>),
    Null,
}

#[derive(Debug, Clone)]
struct ChoiceOption {
    value: ChoiceValue,
    description: Option<CriterionValue>,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub(crate) enum ChoiceValue {
    Text(String),
    Bool(bool),
}

#[derive(Debug, Clone)]
struct ScoreEntry {
    /// A plain string rubric entry, when the source had one.
    text: Option<String>,
    /// A structured rubric entry copied byte-for-byte.
    raw: Option<Vec<u8>>,
    /// OpenAI levels with a separate description cannot be flattened.
    has_description: bool,
}

pub(crate) fn translate_request(
    source: Protocol,
    body: &[u8],
    target: &TargetRoute<'_>,
) -> Result<TranslatedRequest, CodecError> {
    if target.model.is_empty() {
        return Err(CodecError::invalid_body());
    }
    let doc = JsonDoc::parse(body).map_err(|error| match error {
        JsonError::DuplicateKey => {
            CodecError::invalid_json().explain("request contains a duplicate JSON key")
        }
        JsonError::Invalid => CodecError::invalid_json().explain("request body is not valid JSON"),
    })?;
    let root = expect_object(doc.root())?;
    // Decisions are one complete JSON document; no wire accepts a stream
    // control, including native OpenAI `stream_options`.
    if root.contains("stream") || root.contains("stream_options") {
        return Err(CodecError::unsupported().explain(
            "request field \"stream\" is not accepted by a decision protocol; one request is one complete JSON result",
        ));
    }
    let model = required_string(root, "model")?;
    if model.is_empty() {
        return Err(CodecError::invalid_body().explain("request field \"model\" must not be empty"));
    }
    if source == target.protocol {
        return same_wire_request(&doc, root, target);
    }
    let parsed = parse_portable(source, &doc, root)?;
    // A schema-level usage incompatibility is a property of the pair, not of a
    // particular upstream reply. Reject it before any credential, capacity,
    // attempt row or send; a transient omission on a capable wire stays a
    // response-time failure instead of becoming a permanent combination block.
    reject_incompatible_openai_usage(source, target.protocol)?;
    emit_request(parsed, target)
}

fn same_wire_request(
    doc: &JsonDoc<'_>,
    root: &Node,
    target: &TargetRoute<'_>,
) -> Result<TranslatedRequest, CodecError> {
    validate_same_wire_shape(target, root)?;
    let members = root.entries().ok_or_else(CodecError::invalid_body)?;
    let mut out_members = Vec::with_capacity(members.len());
    let mut has_assets = false;
    for (name, value) in members {
        if name == "model" {
            out_members.push((name.clone(), Out::Str(target.model)));
        } else {
            if name == "assets" {
                has_assets = true;
            }
            out_members.push((name.clone(), Out::OwnedRaw(doc.raw(value).to_vec())));
        }
    }
    let body = Out::Object(out_members).to_bytes();
    Ok(TranslatedRequest {
        body,
        danger_zone_images: target.protocol == Protocol::SystemOne
            && target.capabilities.images
            && has_assets,
    })
}

fn validate_same_wire_shape(target: &TargetRoute<'_>, root: &Node) -> Result<(), CodecError> {
    match target.protocol {
        Protocol::SystemOne => {
            validate_native_map(root, target, &["model", "state", "questions", "assets"])
        }
        Protocol::OpenAiDecisions => {
            reject_unknown(root, OPENAI_REQUEST_FIELDS)?;
            if root.get("input").is_none() {
                return Err(missing_field("input"));
            }
            let questions = root
                .get("questions")
                .and_then(Node::as_array)
                .ok_or_else(|| missing_field("questions"))?;
            if questions.is_empty() || questions.len() > 400 {
                return Err(count_error(None, "questions", "1-400", questions.len()));
            }
            Ok(())
        }
        Protocol::GeminiDecisions => {
            reject_unknown(root, &["model", "input", "questions"])?;
            if root.get("input").is_none() {
                return Err(missing_field("input"));
            }
            let questions = root
                .get("questions")
                .and_then(Node::as_object)
                .ok_or_else(|| missing_field("questions"))?;
            if questions.is_empty() {
                return Err(count_error(None, "questions", "at least 1", 0));
            }
            Ok(())
        }
        Protocol::OpenRouterDecisions => validate_native_map(
            root,
            target,
            &[
                "model",
                "state",
                "questions",
                "assets",
                "provider",
                "session_id",
                "trace",
                "user",
            ],
        ),
    }
}

/// Validate the native TypeSafe/OpenRouter envelope and every capability its
/// raw members would exercise before the body is copied unchanged.
fn validate_native_map(
    root: &Node,
    target: &TargetRoute<'_>,
    allowed: &[&str],
) -> Result<(), CodecError> {
    reject_unknown(root, allowed)?;
    let state = root.get("state").ok_or_else(|| missing_field("state"))?;
    if !matches!(
        state.kind(),
        NodeKind::String(_) | NodeKind::Object(_) | NodeKind::Array(_)
    ) {
        return Err(CodecError::invalid_body()
            .explain("request field \"state\" must be a JSON string, object or array"));
    }
    if root.contains("assets") && !target.capabilities.images {
        return Err(CodecError::unsupported()
            .explain("request field \"assets\" requires an image-capable target"));
    }
    let questions = root
        .get("questions")
        .and_then(Node::as_object)
        .ok_or_else(|| missing_field("questions"))?;
    if questions.is_empty() {
        return Err(count_error(None, "questions", "at least 1", 0));
    }
    for (index, (_, question)) in questions.iter().enumerate() {
        let ordinal = index + 1;
        let question = question.as_object().ok_or_else(|| {
            CodecError::invalid_body()
                .explain(format!("{} must be a JSON object", subject(Some(ordinal))))
        })?;
        let mut kind = None;
        let mut criteria = None;
        for (member, value) in question {
            match member.as_str() {
                "type" => kind = Some(value.as_str().unwrap_or("")),
                "instructions" => {}
                "criteria" => criteria = Some(value),
                _ => {
                    return Err(CodecError::unsupported()
                        .explain("question contains a field the selected target cannot represent"))
                }
            }
        }
        match kind {
            Some("noul") => {}
            Some("score") => {
                let limit = if target.protocol == Protocol::SystemOne {
                    "1-10"
                } else {
                    "at least 1"
                };
                let criteria = criteria
                    .and_then(Node::as_array)
                    .ok_or_else(|| count_error(Some(ordinal), "criteria", limit, 0))?;
                if criteria.is_empty()
                    || (target.protocol == Protocol::SystemOne && criteria.len() > 10)
                    || criteria.iter().any(|entry| {
                        !matches!(
                            entry.kind(),
                            NodeKind::String(_) | NodeKind::Object(_) | NodeKind::Array(_)
                        )
                    })
                {
                    return Err(count_error(
                        Some(ordinal),
                        "criteria",
                        limit,
                        criteria.len(),
                    ));
                }
            }
            Some("choice") => {
                let criteria = criteria
                    .and_then(Node::as_object)
                    .ok_or_else(|| count_error(Some(ordinal), "criteria", "at least 1", 0))?;
                if criteria.is_empty() {
                    return Err(count_error(Some(ordinal), "criteria", "at least 1", 0));
                }
            }
            Some("box") => {
                if !target.capabilities.boxes {
                    return Err(CodecError::unsupported()
                        .explain("question type \"box\" requires an explicit box-capable target"));
                }
            }
            Some(_) => {
                return Err(CodecError::unsupported()
                    .explain("question type is not supported by the selected target"))
            }
            None => {
                return Err(CodecError::invalid_body().explain(format!(
                    "{} field \"type\" is required",
                    subject(Some(ordinal))
                )))
            }
        }
    }
    Ok(())
}

fn parse_portable(
    source: Protocol,
    doc: &JsonDoc<'_>,
    root: &Node,
) -> Result<PortableRequest, CodecError> {
    match source {
        Protocol::SystemOne => parse_map_source(doc, root, false),
        Protocol::OpenRouterDecisions => parse_map_source(doc, root, true),
        Protocol::GeminiDecisions => parse_gemini_source(root),
        Protocol::OpenAiDecisions => parse_openai_source(doc, root),
    }
}

fn parse_map_source(
    doc: &JsonDoc<'_>,
    root: &Node,
    open_router: bool,
) -> Result<PortableRequest, CodecError> {
    if open_router {
        reject_unknown(
            root,
            &[
                "model",
                "state",
                "questions",
                "assets",
                "provider",
                "session_id",
                "trace",
                "user",
            ],
        )?;
        for native in ["provider", "session_id", "trace", "user"] {
            if root.contains(native) {
                return Err(CodecError::unsupported().explain(format!(
                    "request field \"{native}\" is not portable across decision protocols"
                )));
            }
        }
    } else {
        reject_unknown(root, &["model", "state", "questions", "assets"])?;
    }

    let state = root.get("state").ok_or_else(|| missing_field("state"))?;
    let mut evidence = match state.kind() {
        NodeKind::String(value) => Evidence::Text(value.clone()),
        NodeKind::Object(_) => Evidence::Object(doc.raw(state).to_vec()),
        NodeKind::Array(_) => Evidence::Array,
        _ => {
            return Err(CodecError::invalid_body()
                .explain("request field \"state\" must be a JSON string, object or array"))
        }
    };

    if let Some(assets) = root.get("assets") {
        evidence = reference_asset(doc, state, assets)?;
    }

    let questions = root
        .get("questions")
        .and_then(Node::as_object)
        .ok_or_else(|| missing_field("questions"))?;
    if questions.is_empty() {
        return Err(count_error(None, "questions", "at least 1", 0));
    }
    let mut parsed = Vec::with_capacity(questions.len());
    for (index, (name, question)) in questions.iter().enumerate() {
        let ordinal = index + 1;
        validate_cross_wire_name(ordinal, name)?;
        parsed.push(parse_map_question(doc, name, question, ordinal)?);
    }
    Ok(PortableRequest {
        evidence,
        questions: parsed,
    })
}

fn reference_asset(
    _doc: &JsonDoc<'_>,
    state: &Node,
    assets: &Node,
) -> Result<Evidence, CodecError> {
    let text = state.as_str().ok_or_else(|| {
        CodecError::unsupported()
            .explain("request field \"assets\" requires a string state placeholder")
    })?;
    let assets = assets.as_object().ok_or_else(|| missing_field("assets"))?;
    if assets.len() != 1 {
        return Err(CodecError::unsupported()
            .explain("request field \"assets\" supports exactly one referenced image asset"));
    }
    let (name, asset) = &assets[0];
    if name != text {
        return Err(CodecError::unsupported()
            .explain("request field \"assets\" must reference the exact state placeholder"));
    }
    let asset = asset
        .as_object()
        .ok_or_else(|| CodecError::invalid_body().explain("asset must be a JSON object"))?;
    let mut kind = None;
    let mut format = None;
    let mut data = None;
    for (key, value) in asset {
        match key.as_str() {
            "type" => kind = value.as_str(),
            "format" => format = value.as_str(),
            "data_base64" => data = value.as_str(),
            _ => {
                return Err(CodecError::unsupported()
                    .explain("asset contains a field the initial image profile cannot carry"))
            }
        }
    }
    if kind != Some("image") {
        return Err(CodecError::unsupported().explain("asset field \"type\" must be \"image\""));
    }
    let format = match format {
        Some("png") => ImageFormat::Png,
        Some("jpg" | "jpeg") => ImageFormat::Jpeg,
        _ => {
            return Err(CodecError::invalid_body()
                .explain("asset field \"format\" must be \"png\", \"jpg\" or \"jpeg\""))
        }
    };
    let data = data.ok_or_else(|| {
        CodecError::invalid_body().explain("asset field \"data_base64\" is required")
    })?;
    validate_image_bytes(format, data)?;
    Ok(Evidence::Image(ImageValue {
        format,
        base64: data.to_owned(),
    }))
}

fn parse_map_question(
    doc: &JsonDoc<'_>,
    name: &str,
    raw: &Node,
    ordinal: usize,
) -> Result<Question, CodecError> {
    let question = raw.as_object().ok_or_else(|| {
        CodecError::invalid_body()
            .explain(format!("{} must be a JSON object", subject(Some(ordinal))))
    })?;
    let mut kind = None;
    let mut instructions = None;
    let mut criteria = None;
    for (key, value) in question {
        match key.as_str() {
            "type" => {
                kind = Some(value.as_str().ok_or_else(|| {
                    CodecError::invalid_body().explain(format!(
                        "{} field \"type\" must be a string",
                        subject(Some(ordinal))
                    ))
                })?)
            }
            "instructions" => instructions = Some(parse_structured_instructions(doc, value)?),
            "criteria" => criteria = Some(value),
            _ => {
                return Err(CodecError::unsupported()
                    .explain("question contains a field the selected target cannot represent"))
            }
        }
    }
    let kind = match kind.ok_or_else(|| {
        CodecError::invalid_body().explain(format!(
            "{} field \"type\" is required",
            subject(Some(ordinal))
        ))
    })? {
        "noul" => QuestionKind::Binary,
        "choice" => QuestionKind::Choice,
        "score" => QuestionKind::Score,
        "box" => QuestionKind::Box,
        _ => {
            return Err(CodecError::unsupported()
                .explain("question type is not supported by the selected target"))
        }
    };
    let mut binary = BinaryCriteria::default();
    let mut choices = Vec::new();
    let mut score = Vec::new();
    match kind {
        QuestionKind::Binary => {
            if let Some(criteria) = criteria {
                let members = criteria.as_object().ok_or_else(|| {
                    CodecError::invalid_body().explain(format!(
                        "{} field \"criteria\" must be a JSON object",
                        subject(Some(ordinal))
                    ))
                })?;
                for (key, value) in members {
                    match key.as_str() {
                        "true" => binary.true_value = Some(parse_criterion(doc, value, ordinal)?),
                        "false" => binary.false_value = Some(parse_criterion(doc, value, ordinal)?),
                        _ => {
                            return Err(CodecError::unsupported().explain(format!(
                                "{} field \"criteria\" contains a key the selected target cannot represent",
                                subject(Some(ordinal))
                            )))
                        }
                    }
                }
            }
        }
        QuestionKind::Choice => {
            let criteria = criteria
                .and_then(Node::as_object)
                .ok_or_else(|| count_error(Some(ordinal), "criteria", "1-255", 0))?;
            if criteria.is_empty() || criteria.len() > 255 {
                return Err(count_error(
                    Some(ordinal),
                    "criteria",
                    "1-255",
                    criteria.len(),
                ));
            }
            for (value, description) in criteria {
                choices.push(ChoiceOption {
                    value: ChoiceValue::Text(value.clone()),
                    description: Some(parse_criterion(doc, description, ordinal)?),
                });
            }
        }
        QuestionKind::Score => {
            let criteria = criteria
                .and_then(Node::as_array)
                .ok_or_else(|| count_error(Some(ordinal), "criteria", "1-255", 0))?;
            if criteria.is_empty() || criteria.len() > 255 {
                return Err(count_error(
                    Some(ordinal),
                    "criteria",
                    "1-255",
                    criteria.len(),
                ));
            }
            for entry in criteria {
                score.push(parse_score_entry(doc, ordinal, entry)?);
            }
        }
        QuestionKind::Box => {
            if criteria.is_some() {
                return Err(
                    CodecError::unsupported().explain("a box question does not accept criteria")
                );
            }
        }
    }
    Ok(Question {
        ordinal,
        name: name.to_owned(),
        kind,
        instructions,
        binary,
        choices,
        score,
    })
}

fn parse_criterion(
    doc: &JsonDoc<'_>,
    raw: &Node,
    ordinal: usize,
) -> Result<CriterionValue, CodecError> {
    match raw.kind() {
        NodeKind::String(value) => Ok(CriterionValue::Text(value.clone())),
        NodeKind::Object(_) | NodeKind::Array(_) => Ok(CriterionValue::Raw(doc.raw(raw).to_vec())),
        NodeKind::Null => Ok(CriterionValue::Null),
        _ => Err(CodecError::invalid_body().explain(format!(
            "{} field \"criteria\" values must be strings, objects, arrays or null",
            subject(Some(ordinal))
        ))),
    }
}

fn parse_score_entry(
    doc: &JsonDoc<'_>,
    ordinal: usize,
    raw: &Node,
) -> Result<ScoreEntry, CodecError> {
    match raw.kind() {
        NodeKind::String(value) => {
            if value.is_empty() {
                return Err(CodecError::invalid_body().explain(format!(
                    "{} field \"criteria\" entries must not be empty",
                    subject(Some(ordinal))
                )));
            }
            Ok(ScoreEntry {
                text: Some(value.clone()),
                raw: None,
                has_description: false,
            })
        }
        NodeKind::Object(_) | NodeKind::Array(_) => Ok(ScoreEntry {
            text: None,
            raw: Some(doc.raw(raw).to_vec()),
            has_description: false,
        }),
        _ => Err(CodecError::invalid_body().explain(format!(
            "{} field \"criteria\" entries must be strings, objects or arrays",
            subject(Some(ordinal))
        ))),
    }
}

fn parse_structured_instructions(
    doc: &JsonDoc<'_>,
    raw: &Node,
) -> Result<Instructions, CodecError> {
    match raw.kind() {
        NodeKind::String(value) => Ok(Instructions::Text(value.clone())),
        NodeKind::Object(_) | NodeKind::Array(_) => Ok(Instructions::Raw(doc.raw(raw).to_vec())),
        NodeKind::Null => Err(CodecError::invalid_body()),
        _ => Err(CodecError::invalid_body()),
    }
}

fn parse_gemini_source(root: &Node) -> Result<PortableRequest, CodecError> {
    reject_unknown(root, &["model", "input", "questions"])?;
    let input = root.get("input").ok_or_else(|| missing_field("input"))?;
    let evidence = parse_gemini_input(input)?;
    let questions = root
        .get("questions")
        .and_then(Node::as_object)
        .ok_or_else(|| missing_field("questions"))?;
    if questions.is_empty() || questions.len() > 1_000 {
        return Err(count_error(None, "questions", "1-1000", questions.len()));
    }
    let mut parsed = Vec::with_capacity(questions.len());
    for (index, (name, question)) in questions.iter().enumerate() {
        let ordinal = index + 1;
        validate_cross_wire_name(ordinal, name)?;
        parsed.push(parse_gemini_question(name, question, ordinal)?);
    }
    Ok(PortableRequest {
        evidence,
        questions: parsed,
    })
}

fn parse_gemini_input(input: &Node) -> Result<Evidence, CodecError> {
    match input.kind() {
        NodeKind::String(value) => Ok(Evidence::Text(value.clone())),
        NodeKind::Object(_) => parse_gemini_media(input),
        NodeKind::Array(items) => {
            if items.len() != 1 {
                return Err(CodecError::unsupported()
                    .explain("the initial portable image profile accepts one shared input part"));
            }
            match items[0].kind() {
                NodeKind::String(value) => Ok(Evidence::Text(value.clone())),
                NodeKind::Object(_) => {
                    let item = &items[0];
                    if item.get("type").and_then(Node::as_str) == Some("text") {
                        let text = item
                            .get("text")
                            .and_then(Node::as_str)
                            .ok_or_else(|| missing_field("input[0].text"))?;
                        Ok(Evidence::Text(text.to_owned()))
                    } else {
                        parse_gemini_media(item)
                    }
                }
                _ => Err(CodecError::unsupported().explain(
                    "request field \"input\" has a part the initial profile cannot carry",
                )),
            }
        }
        _ => Err(CodecError::invalid_body()
            .explain("request field \"input\" must be a string, object or array")),
    }
}

fn parse_gemini_media(raw: &Node) -> Result<Evidence, CodecError> {
    let members = raw
        .as_object()
        .ok_or_else(|| CodecError::invalid_body().explain("input media must be a JSON object"))?;
    let mut kind = None;
    let mut mime = None;
    let mut data = None;
    let mut uri = None;
    for (key, value) in members {
        match key.as_str() {
            "type" => kind = value.as_str(),
            "mime_type" => mime = value.as_str(),
            "data" => data = value.as_str(),
            "uri" => uri = value.as_str(),
            "resolution" | "processing" => {
                return Err(CodecError::unsupported()
                    .explain("media controls are not part of the initial portable image profile"))
            }
            _ => {
                return Err(CodecError::unsupported()
                    .explain("media contains a field the initial image profile cannot carry"))
            }
        }
    }
    if uri.is_some() {
        return Err(CodecError::unsupported().explain(
            "remote media URIs are not part of the initial portable inline-image profile",
        ));
    }
    if kind != Some("image") {
        return Err(CodecError::unsupported()
            .explain("the initial portable media profile supports images only"));
    }
    let (format, base64) = match mime {
        Some("image/png") => (
            ImageFormat::Png,
            data.ok_or_else(|| {
                CodecError::invalid_body().explain("image media requires inline field \"data\"")
            })?,
        ),
        Some("image/jpeg") => (
            ImageFormat::Jpeg,
            data.ok_or_else(|| {
                CodecError::invalid_body().explain("image media requires inline field \"data\"")
            })?,
        ),
        _ => {
            return Err(CodecError::invalid_body().explain(
                "image media field \"mime_type\" must be \"image/png\" or \"image/jpeg\"",
            ))
        }
    };
    validate_image_bytes(format, base64)?;
    Ok(Evidence::Image(ImageValue {
        format,
        base64: base64.to_owned(),
    }))
}

fn parse_gemini_question(name: &str, raw: &Node, ordinal: usize) -> Result<Question, CodecError> {
    let question = raw.as_object().ok_or_else(|| {
        CodecError::invalid_body()
            .explain(format!("{} must be a JSON object", subject(Some(ordinal))))
    })?;
    let mut kind = None;
    let mut instructions = None;
    let mut criteria = None;
    for (key, value) in question {
        match key.as_str() {
            "type" => {
                kind = Some(value.as_str().ok_or_else(|| {
                    CodecError::invalid_body().explain(format!(
                        "{} field \"type\" must be a string",
                        subject(Some(ordinal))
                    ))
                })?)
            }
            "instructions" => instructions = Some(parse_gemini_instructions(value)?),
            "criteria" => criteria = Some(value),
            _ => {
                return Err(CodecError::unsupported()
                    .explain("question contains a field the selected target cannot represent"))
            }
        }
    }
    let kind = match kind.ok_or_else(|| {
        CodecError::invalid_body().explain(format!(
            "{} field \"type\" is required",
            subject(Some(ordinal))
        ))
    })? {
        "noul" => QuestionKind::Binary,
        "choice" => QuestionKind::Choice,
        "score" => QuestionKind::Score,
        _ => {
            return Err(CodecError::unsupported()
                .explain("question type is not supported by the selected target"))
        }
    };
    let mut binary = BinaryCriteria::default();
    let mut choices = Vec::new();
    let mut score = Vec::new();
    match kind {
        QuestionKind::Binary => {
            if let Some(criteria) = criteria {
                let members = criteria.as_object().ok_or_else(CodecError::invalid_body)?;
                for (key, value) in members {
                    let text = value.as_str().ok_or_else(CodecError::unsupported)?;
                    match key.as_str() {
                        "true_description" => {
                            binary.true_value = Some(CriterionValue::Text(text.to_owned()))
                        }
                        "false_description" => {
                            binary.false_value = Some(CriterionValue::Text(text.to_owned()))
                        }
                        _ => return Err(CodecError::unsupported()),
                    }
                }
            }
        }
        QuestionKind::Choice => {
            let criteria = criteria
                .and_then(Node::as_object)
                .ok_or_else(|| count_error(Some(ordinal), "criteria", "2-255", 0))?;
            if criteria.len() < 2 || criteria.len() > 255 {
                return Err(count_error(
                    Some(ordinal),
                    "criteria",
                    "2-255",
                    criteria.len(),
                ));
            }
            for (value, description) in criteria {
                validate_gemini_option_id(ordinal, value)?;
                let text = description.as_str().ok_or_else(|| {
                    CodecError::unsupported().explain(format!(
                        "{} field \"criteria\" descriptions must be strings",
                        subject(Some(ordinal))
                    ))
                })?;
                choices.push(ChoiceOption {
                    value: ChoiceValue::Text(value.clone()),
                    description: Some(CriterionValue::Text(text.to_owned())),
                });
            }
        }
        QuestionKind::Score => {
            let criteria = criteria
                .and_then(Node::as_array)
                .ok_or_else(|| count_error(Some(ordinal), "criteria", "2-255", 0))?;
            if criteria.len() < 2 || criteria.len() > 255 {
                return Err(count_error(
                    Some(ordinal),
                    "criteria",
                    "2-255",
                    criteria.len(),
                ));
            }
            for entry in criteria {
                let text = entry.as_str().ok_or_else(|| {
                    CodecError::invalid_body().explain(format!(
                        "{} field \"criteria\" entries must be strings",
                        subject(Some(ordinal))
                    ))
                })?;
                if text.is_empty() {
                    return Err(CodecError::invalid_body().explain(format!(
                        "{} field \"criteria\" entries must not be empty",
                        subject(Some(ordinal))
                    )));
                }
                score.push(ScoreEntry {
                    text: Some(text.to_owned()),
                    raw: None,
                    has_description: false,
                });
            }
        }
        QuestionKind::Box => unreachable!(),
    }
    Ok(Question {
        ordinal,
        name: name.to_owned(),
        kind,
        instructions,
        binary,
        choices,
        score,
    })
}

fn parse_gemini_instructions(raw: &Node) -> Result<Instructions, CodecError> {
    match raw.kind() {
        NodeKind::String(value) => Ok(Instructions::Text(value.clone())),
        NodeKind::Object(members) => parse_gemini_text_block(members).map(Instructions::Text),
        NodeKind::Array(items) => {
            if items.len() != 1 {
                return Err(CodecError::unsupported());
            }
            let members = items[0].as_object().ok_or_else(CodecError::unsupported)?;
            parse_gemini_text_block(members).map(Instructions::Text)
        }
        _ => Err(CodecError::invalid_body()),
    }
}

fn parse_gemini_text_block(members: &[(String, Node)]) -> Result<String, CodecError> {
    let mut kind = None;
    let mut text = None;
    for (key, value) in members {
        match key.as_str() {
            "type" => kind = value.as_str(),
            "text" => text = value.as_str(),
            _ => return Err(CodecError::unsupported()),
        }
    }
    if kind != Some("text") {
        return Err(CodecError::unsupported());
    }
    Ok(text.ok_or_else(CodecError::invalid_body)?.to_owned())
}

fn parse_openai_source(doc: &JsonDoc<'_>, root: &Node) -> Result<PortableRequest, CodecError> {
    reject_unknown(root, OPENAI_REQUEST_FIELDS)?;
    for native in [
        "prompt_cache_key",
        "prompt_cache_options",
        "safety_identifier",
    ] {
        if root.contains(native) {
            return Err(CodecError::unsupported().explain(format!(
                "request field \"{native}\" is not portable across decision protocols"
            )));
        }
    }
    let input = root.get("input").ok_or_else(|| missing_field("input"))?;
    let evidence = parse_openai_input(doc, input)?;
    let questions = root
        .get("questions")
        .and_then(Node::as_array)
        .ok_or_else(|| missing_field("questions"))?;
    if questions.is_empty() || questions.len() > 400 {
        return Err(count_error(None, "questions", "1-400", questions.len()));
    }
    let mut parsed = Vec::with_capacity(questions.len());
    let mut names = Vec::with_capacity(questions.len());
    for (index, question) in questions.iter().enumerate() {
        let ordinal = index + 1;
        let q = parse_openai_question(question, ordinal)?;
        if names.iter().any(|name| name == &q.name) {
            return Err(unique_error(Some(ordinal), "name"));
        }
        names.push(q.name.clone());
        validate_cross_wire_name(ordinal, &q.name)?;
        parsed.push(q);
    }
    Ok(PortableRequest {
        evidence,
        questions: parsed,
    })
}

fn parse_openai_input(doc: &JsonDoc<'_>, input: &Node) -> Result<Evidence, CodecError> {
    match input.kind() {
        NodeKind::String(value) => Ok(Evidence::Text(value.clone())),
        NodeKind::Array(items) => {
            if items.len() != 1 {
                return Err(CodecError::unsupported()
                    .explain("the initial portable image profile accepts one shared input item"));
            }
            let item = items[0].as_object().ok_or_else(|| {
                CodecError::invalid_body()
                    .explain("request field \"input\" items must be JSON objects")
            })?;
            let mut role = None;
            let mut content = None;
            for (key, value) in item {
                match key.as_str() {
                    "role" => role = value.as_str(),
                    "content" => content = Some(value),
                    _ => {
                        return Err(CodecError::unsupported().explain(
                            "input item contains a field the initial profile cannot carry",
                        ))
                    }
                }
            }
            if role != Some("user") {
                return Err(CodecError::unsupported()
                    .explain("conversation history is not portable between decision protocols"));
            }
            let content = content.ok_or_else(|| missing_field("input[0].content"))?;
            parse_openai_content(doc, content)
        }
        _ => {
            Err(CodecError::invalid_body()
                .explain("request field \"input\" must be a string or array"))
        }
    }
}

fn parse_openai_content(doc: &JsonDoc<'_>, content: &Node) -> Result<Evidence, CodecError> {
    if let Some(text) = content.as_str() {
        return Ok(Evidence::Text(text.to_owned()));
    }
    let parts = content.as_array().ok_or_else(|| {
        CodecError::invalid_body().explain("input message content must be a string or array")
    })?;
    if parts.len() != 1 {
        return Err(CodecError::unsupported()
            .explain("the initial portable image profile accepts one content part"));
    }
    let part = parts[0].as_object().ok_or_else(|| {
        CodecError::invalid_body().explain("input content parts must be JSON objects")
    })?;
    let mut kind = None;
    let mut text = None;
    let mut data = None;
    let mut image_url = None;
    for (key, value) in part {
        match key.as_str() {
            "type" => kind = value.as_str(),
            "text" => text = value.as_str(),
            "data" => data = Some(value),
            "image_url" => image_url = value.as_str(),
            "prompt_cache_breakpoint" => {
                return Err(CodecError::unsupported()
                    .explain("request field \"prompt_cache_breakpoint\" is not portable"))
            }
            "detail" => {
                return Err(CodecError::unsupported().explain(
                    "image field \"detail\" is not part of the initial portable image profile",
                ))
            }
            _ => {
                return Err(CodecError::unsupported()
                    .explain("input part contains a field the initial profile cannot carry"))
            }
        }
    }
    match kind {
        Some("input_text") => Ok(Evidence::Text(
            text.ok_or_else(|| missing_field("input[0].content[0].text"))?
                .to_owned(),
        )),
        Some("input_json") => {
            let data = data.ok_or_else(|| missing_field("input[0].content[0].data"))?;
            if data.as_object().is_none() {
                return Err(CodecError::unsupported()
                    .explain("only one plain JSON object can map between these decision wires"));
            }
            Ok(Evidence::Object(doc.raw(data).to_vec()))
        }
        Some("input_image") => {
            let url = image_url.ok_or_else(CodecError::invalid_body)?;
            parse_image_data_url(url).map(Evidence::Image)
        }
        _ => Err(CodecError::unsupported()),
    }
}

fn parse_openai_question(raw: &Node, ordinal: usize) -> Result<Question, CodecError> {
    let question = raw.as_object().ok_or_else(|| {
        CodecError::invalid_body().explain("questions entries must be JSON objects")
    })?;
    let mut kind = None;
    let mut name = None;
    let mut instructions = None;
    let mut choices = None;
    let mut levels = None;
    for (key, value) in question {
        match key.as_str() {
            "type" => kind = value.as_str(),
            "name" => name = value.as_str(),
            "instructions" => instructions = Some(parse_openai_instructions(value)?),
            "choices" => choices = Some(value),
            "levels" => levels = Some(value),
            _ => {
                return Err(CodecError::unsupported()
                    .explain("question contains a field the selected target cannot represent"))
            }
        }
    }
    let name = name
        .filter(|value| !value.is_empty())
        .ok_or_else(|| question_name_error(ordinal))?
        .to_owned();
    let kind = match kind.ok_or_else(|| {
        CodecError::invalid_body().explain(format!(
            "{} field \"type\" is required",
            subject(Some(ordinal))
        ))
    })? {
        "predicate" => QuestionKind::Binary,
        "choice" => QuestionKind::Choice,
        "score" => QuestionKind::Score,
        _ => {
            return Err(CodecError::unsupported()
                .explain("question type is not supported by the selected target"))
        }
    };
    let mut parsed = Question {
        ordinal,
        name,
        kind,
        instructions,
        binary: BinaryCriteria::default(),
        choices: Vec::new(),
        score: Vec::new(),
    };
    match kind {
        QuestionKind::Binary => {
            if choices.is_some() || levels.is_some() {
                return Err(CodecError::unsupported());
            }
        }
        QuestionKind::Choice => {
            let options = choices
                .and_then(Node::as_array)
                .ok_or_else(|| count_error(Some(ordinal), "choices", "2-255", 0))?;
            if options.len() < 2 || options.len() > 255 {
                return Err(count_error(
                    Some(ordinal),
                    "choices",
                    "2-255",
                    options.len(),
                ));
            }
            let mut seen: Vec<ChoiceValue> = Vec::with_capacity(options.len());
            for option in options {
                let option = option.as_object().ok_or_else(|| {
                    CodecError::invalid_body().explain(format!(
                        "{} field \"choices\" entries must be JSON objects",
                        subject(Some(ordinal))
                    ))
                })?;
                let mut value = None;
                let mut description = None;
                for (key, field) in option {
                    match key.as_str() {
                        "value" => {
                            value = Some(match field.kind() {
                                NodeKind::String(text) => ChoiceValue::Text(text.clone()),
                                NodeKind::Bool(boolean) => ChoiceValue::Bool(*boolean),
                                _ => {
                                    return Err(CodecError::invalid_body().explain(format!(
                                        "{} field \"choices.value\" must be a string or boolean",
                                        subject(Some(ordinal))
                                    )))
                                }
                            })
                        }
                        "description" => {
                            description = Some(CriterionValue::Text(
                                field
                                    .as_str()
                                    .ok_or_else(|| {
                                        CodecError::invalid_body().explain(format!(
                                            "{} field \"choices.description\" must be a string",
                                            subject(Some(ordinal))
                                        ))
                                    })?
                                    .to_owned(),
                            ))
                        }
                        _ => {
                            return Err(CodecError::unsupported().explain(
                                "choice contains a field the selected target cannot represent",
                            ))
                        }
                    }
                }
                let value = value.ok_or_else(|| {
                    CodecError::invalid_body().explain(format!(
                        "{} field \"choices.value\" is required",
                        subject(Some(ordinal))
                    ))
                })?;
                if seen.contains(&value) {
                    return Err(unique_error(Some(ordinal), "choices"));
                }
                seen.push(value.clone());
                parsed.choices.push(ChoiceOption { value, description });
            }
        }
        QuestionKind::Score => {
            let entries = levels
                .and_then(Node::as_array)
                .ok_or_else(|| count_error(Some(ordinal), "levels", "2-10", 0))?;
            if entries.len() < 2 || entries.len() > 10 {
                return Err(count_error(Some(ordinal), "levels", "2-10", entries.len()));
            }
            for entry in entries {
                let entry = entry.as_object().ok_or_else(|| {
                    CodecError::invalid_body().explain(format!(
                        "{} field \"levels\" entries must be JSON objects",
                        subject(Some(ordinal))
                    ))
                })?;
                let mut label = None;
                let mut has_description = false;
                for (key, field) in entry {
                    match key.as_str() {
                        "label" => label = field.as_str(),
                        "description" => {
                            if !field.is_null() {
                                has_description = true;
                            }
                        }
                        _ => {
                            return Err(CodecError::unsupported().explain(
                                "score level contains a field the selected target cannot represent",
                            ))
                        }
                    }
                }
                let label = label.filter(|value| !value.is_empty()).ok_or_else(|| {
                    CodecError::invalid_body().explain(format!(
                        "{} field \"levels.label\" is required and must not be empty",
                        subject(Some(ordinal))
                    ))
                })?;
                parsed.score.push(ScoreEntry {
                    text: Some(label.to_owned()),
                    raw: None,
                    has_description,
                });
            }
        }
        QuestionKind::Box => unreachable!(),
    }
    Ok(parsed)
}

fn parse_openai_instructions(raw: &Node) -> Result<Instructions, CodecError> {
    match raw.kind() {
        NodeKind::String(value) => Ok(Instructions::Text(value.clone())),
        NodeKind::Array(items) => {
            if items.len() != 1 {
                return Err(CodecError::unsupported());
            }
            let part = items[0].as_object().ok_or_else(CodecError::unsupported)?;
            let mut kind = None;
            let mut text = None;
            for (key, value) in part {
                match key.as_str() {
                    "type" => kind = value.as_str(),
                    "text" => text = value.as_str(),
                    _ => return Err(CodecError::unsupported()),
                }
            }
            if kind != Some("input_text") {
                return Err(CodecError::unsupported());
            }
            Ok(Instructions::Text(
                text.ok_or_else(CodecError::invalid_body)?.to_owned(),
            ))
        }
        _ => Err(CodecError::unsupported()),
    }
}

fn emit_request(
    request: PortableRequest,
    target: &TargetRoute<'_>,
) -> Result<TranslatedRequest, CodecError> {
    validate_target_counts(target.protocol, &request.questions)?;
    let mut members = vec![("model".to_owned(), Out::Str(target.model))];
    let mut danger_zone_images = false;
    match target.protocol {
        Protocol::SystemOne | Protocol::OpenRouterDecisions => {
            let (evidence, assets) = map_evidence(request.evidence, target)?;
            members.push(("state".to_owned(), evidence));
            members.push((
                "questions".to_owned(),
                emit_questions_map(&request.questions, target)?,
            ));
            if let Some(assets) = assets {
                members.push(("assets".to_owned(), assets));
                if target.protocol == Protocol::SystemOne {
                    danger_zone_images = true;
                }
            }
        }
        Protocol::GeminiDecisions => {
            let evidence = gemini_evidence(request.evidence, target)?;
            members.push(("input".to_owned(), evidence));
            members.push((
                "questions".to_owned(),
                emit_questions_map(&request.questions, target)?,
            ));
        }
        Protocol::OpenAiDecisions => {
            let evidence = openai_evidence(request.evidence, target)?;
            members.push(("input".to_owned(), evidence));
            members.push((
                "questions".to_owned(),
                emit_questions_array(&request.questions, target)?,
            ));
        }
    }
    Ok(TranslatedRequest {
        body: Out::Object(members).to_bytes(),
        danger_zone_images,
    })
}

fn map_evidence(
    evidence: Evidence,
    target: &TargetRoute<'_>,
) -> Result<(Out<'static>, Option<Out<'static>>), CodecError> {
    match evidence {
        Evidence::Text(text) => Ok((Out::OwnedStr(text), None)),
        Evidence::Object(raw) => {
            if !target.capabilities.structured {
                return Err(CodecError::unsupported().explain(
                    "request field \"state\" carries a structured object the selected target cannot represent",
                ));
            }
            Ok((Out::OwnedRaw(raw), None))
        }
        Evidence::Array => Err(CodecError::unsupported().explain(
            "request field \"state\" is an array whose media, history or plain-JSON meaning cannot be guessed",
        )),
        Evidence::Image(image) => {
            if !target.capabilities.images {
                return Err(CodecError::unsupported()
                    .explain("request image requires an image-capable target"));
            }
            if target.protocol == Protocol::SystemOne {
                let (state, assets) = asset_evidence(image);
                Ok((state, Some(assets)))
            } else {
                let placeholder = "decision_image";
                let assets = Out::Object(vec![(
                    placeholder.to_owned(),
                    Out::Object(vec![
                        ("type".to_owned(), Out::Str("image")),
                        ("format".to_owned(), Out::Str(image.format.asset_name())),
                        ("data_base64".to_owned(), Out::OwnedStr(image.base64)),
                    ]),
                )]);
                Ok((Out::Str(placeholder), Some(assets)))
            }
        }
    }
}

fn gemini_evidence(
    evidence: Evidence,
    target: &TargetRoute<'_>,
) -> Result<Out<'static>, CodecError> {
    match evidence {
        Evidence::Text(text) => Ok(Out::OwnedStr(text)),
        Evidence::Object(_) | Evidence::Array => Err(CodecError::unsupported()
            .explain("gemini-decisions accepts only text or supported media in the shared input")),
        Evidence::Image(image) => {
            if !target.capabilities.images {
                return Err(CodecError::unsupported()
                    .explain("request image requires an image-capable target"));
            }
            Ok(Out::Object(vec![
                ("type".to_owned(), Out::Str("image")),
                ("mime_type".to_owned(), Out::Str(image.format.mime())),
                ("data".to_owned(), Out::OwnedStr(image.base64)),
            ]))
        }
    }
}

fn openai_evidence(
    evidence: Evidence,
    target: &TargetRoute<'_>,
) -> Result<Out<'static>, CodecError> {
    match evidence {
        Evidence::Text(text) => Ok(Out::OwnedStr(text)),
        Evidence::Object(raw) => Ok(Out::Array(vec![Out::Object(vec![
            ("role".to_owned(), Out::Str("user")),
            (
                "content".to_owned(),
                Out::Array(vec![Out::Object(vec![
                    ("type".to_owned(), Out::Str("input_json")),
                    ("data".to_owned(), Out::OwnedRaw(raw)),
                ])]),
            ),
        ])])),
        Evidence::Array => Err(CodecError::unsupported().explain(
            "request field \"state\" is an array whose media, history or plain-JSON meaning cannot be guessed",
        )),
        Evidence::Image(image) => {
            if !target.capabilities.images {
                return Err(CodecError::unsupported()
                    .explain("request image requires an image-capable target"));
            }
            let url = format!("data:{};base64,{}", image.format.mime(), image.base64);
            Ok(Out::Array(vec![Out::Object(vec![
                ("role".to_owned(), Out::Str("user")),
                (
                    "content".to_owned(),
                    Out::Array(vec![Out::Object(vec![
                        ("type".to_owned(), Out::Str("input_image")),
                        ("image_url".to_owned(), Out::OwnedStr(url)),
                    ])]),
                ),
            ])]))
        }
    }
}

fn asset_evidence(image: ImageValue) -> (Out<'static>, Out<'static>) {
    let placeholder = "decision_image";
    (
        Out::Str(placeholder),
        Out::Object(vec![(
            placeholder.to_owned(),
            Out::Object(vec![
                ("type".to_owned(), Out::Str("image")),
                ("format".to_owned(), Out::Str(image.format.asset_name())),
                ("data_base64".to_owned(), Out::OwnedStr(image.base64)),
            ]),
        )]),
    )
}

fn validate_target_counts(target: Protocol, questions: &[Question]) -> Result<(), CodecError> {
    match target {
        Protocol::OpenAiDecisions => {
            if questions.is_empty() || questions.len() > 400 {
                return Err(unsupported_count_error(
                    None,
                    "questions",
                    "1-400",
                    questions.len(),
                ));
            }
        }
        Protocol::GeminiDecisions => {
            if questions.is_empty() || questions.len() > 1_000 {
                return Err(unsupported_count_error(
                    None,
                    "questions",
                    "1-1000",
                    questions.len(),
                ));
            }
        }
        Protocol::SystemOne | Protocol::OpenRouterDecisions => {
            if questions.is_empty() {
                return Err(unsupported_count_error(None, "questions", "at least 1", 0));
            }
        }
    }
    Ok(())
}

fn emit_questions_map(
    questions: &[Question],
    target: &TargetRoute<'_>,
) -> Result<Out<'static>, CodecError> {
    let mut sorted: Vec<&Question> = questions.iter().collect();
    sorted.sort_by(|a, b| a.name.as_bytes().cmp(b.name.as_bytes()));
    let mut members = Vec::with_capacity(sorted.len());
    for question in sorted {
        members.push((question.name.clone(), emit_question(question, target)?));
    }
    Ok(Out::Object(members))
}

fn emit_questions_array(
    questions: &[Question],
    target: &TargetRoute<'_>,
) -> Result<Out<'static>, CodecError> {
    let mut sorted: Vec<&Question> = questions.iter().collect();
    sorted.sort_by(|a, b| a.name.as_bytes().cmp(b.name.as_bytes()));
    let mut items = Vec::with_capacity(sorted.len());
    for question in sorted {
        items.push(emit_question(question, target)?);
    }
    Ok(Out::Array(items))
}

fn emit_question(
    question: &Question,
    target: &TargetRoute<'_>,
) -> Result<Out<'static>, CodecError> {
    match question.kind {
        QuestionKind::Binary => emit_binary(question, target),
        QuestionKind::Choice => emit_choice(question, target),
        QuestionKind::Score => emit_score(question, target),
        QuestionKind::Box => emit_box(question, target),
    }
}

fn emit_binary(question: &Question, target: &TargetRoute<'_>) -> Result<Out<'static>, CodecError> {
    let mut members = Vec::new();
    match target.protocol {
        Protocol::SystemOne | Protocol::OpenRouterDecisions => {
            members.push(("type".to_owned(), Out::Str("noul")));
            push_instructions(&mut members, &question.instructions, target)?;
            if !question.binary.is_empty() {
                let mut criteria = Vec::new();
                if let Some(value) = &question.binary.true_value {
                    criteria.push(("true".to_owned(), emit_criterion(value, target)?));
                }
                if let Some(value) = &question.binary.false_value {
                    criteria.push(("false".to_owned(), emit_criterion(value, target)?));
                }
                members.push(("criteria".to_owned(), Out::Object(criteria)));
            }
        }
        Protocol::GeminiDecisions => {
            members.push(("type".to_owned(), Out::Str("noul")));
            push_instructions(&mut members, &question.instructions, target)?;
            if !question.binary.is_empty() {
                let mut criteria = Vec::new();
                for (value, source_field, target_field) in [
                    (
                        &question.binary.true_value,
                        "criteria.true",
                        "true_description",
                    ),
                    (
                        &question.binary.false_value,
                        "criteria.false",
                        "false_description",
                    ),
                ] {
                    let Some(value) = value else { continue };
                    let CriterionValue::Text(text) = value else {
                        return Err(CodecError::unsupported().explain(format!(
                            "{} field \"{source_field}\" must be a string on gemini-decisions",
                            subject(Some(question.ordinal))
                        )));
                    };
                    criteria.push((target_field.to_owned(), Out::OwnedStr(text.clone())));
                }
                members.push(("criteria".to_owned(), Out::Object(criteria)));
            }
        }
        Protocol::OpenAiDecisions => {
            if !question.binary.is_empty() {
                return Err(CodecError::unsupported().explain(format!(
                    "{} field \"criteria\" has no predicate representation on openai-decisions",
                    subject(Some(question.ordinal))
                )));
            }
            members.push(("type".to_owned(), Out::Str("predicate")));
            members.push(("name".to_owned(), Out::OwnedStr(question.name.clone())));
            push_instructions(&mut members, &question.instructions, target)?;
        }
    }
    Ok(Out::Object(members))
}

fn emit_criterion(
    value: &CriterionValue,
    target: &TargetRoute<'_>,
) -> Result<Out<'static>, CodecError> {
    match value {
        CriterionValue::Text(text) => Ok(Out::OwnedStr(text.clone())),
        CriterionValue::Raw(raw) => {
            if !target.capabilities.structured {
                return Err(CodecError::unsupported()
                    .explain("structured criteria require an explicitly capable target"));
            }
            Ok(Out::OwnedRaw(raw.clone()))
        }
        CriterionValue::Null => Ok(Out::Null),
    }
}

fn emit_choice(question: &Question, target: &TargetRoute<'_>) -> Result<Out<'static>, CodecError> {
    match target.protocol {
        Protocol::SystemOne | Protocol::OpenRouterDecisions => {
            let mut sorted: Vec<&ChoiceOption> = question.choices.iter().collect();
            sorted.sort_by(|a, b| choice_key(a).as_bytes().cmp(choice_key(b).as_bytes()));
            let mut criteria = Vec::with_capacity(sorted.len());
            for option in sorted {
                let key = match &option.value {
                    ChoiceValue::Text(text) => text.clone(),
                    ChoiceValue::Bool(_) => {
                        return Err(CodecError::unsupported().explain(format!(
                            "{} field \"criteria\" cannot coerce a boolean option to a string key",
                            subject(Some(question.ordinal))
                        )))
                    }
                };
                let value = match &option.description {
                    Some(description) => emit_criterion(description, target)?,
                    None => Out::Null,
                };
                criteria.push((key, value));
            }
            if question.choices.is_empty() || question.choices.len() > 255 {
                return Err(unsupported_count_error(
                    Some(question.ordinal),
                    "criteria",
                    "1-255",
                    question.choices.len(),
                ));
            }
            let mut members = Vec::new();
            members.push(("type".to_owned(), Out::Str("choice")));
            push_instructions(&mut members, &question.instructions, target)?;
            members.push(("criteria".to_owned(), Out::Object(criteria)));
            Ok(Out::Object(members))
        }
        Protocol::OpenAiDecisions => {
            if question.choices.len() < 2 || question.choices.len() > 255 {
                return Err(unsupported_count_error(
                    Some(question.ordinal),
                    "choices",
                    "2-255",
                    question.choices.len(),
                ));
            }
            let mut sorted: Vec<&ChoiceOption> = question.choices.iter().collect();
            sorted.sort_by(|a, b| choice_key(a).as_bytes().cmp(choice_key(b).as_bytes()));
            let mut options = Vec::with_capacity(sorted.len());
            for option in sorted {
                let value = match &option.value {
                    ChoiceValue::Text(text) => Out::OwnedStr(text.clone()),
                    ChoiceValue::Bool(_) => {
                        return Err(CodecError::unsupported().explain(format!(
                            "{} field \"choices.value\" cannot coerce a boolean to a string",
                            subject(Some(question.ordinal))
                        )))
                    }
                };
                let mut fields = vec![("value".to_owned(), value)];
                match &option.description {
                    Some(CriterionValue::Text(text)) => {
                        fields.push(("description".to_owned(), Out::OwnedStr(text.clone())))
                    }
                    Some(CriterionValue::Raw(_)) | Some(CriterionValue::Null) => {
                        return Err(CodecError::unsupported().explain(format!(
                            "{} field \"choices.description\" has no string destination",
                            subject(Some(question.ordinal))
                        )))
                    }
                    None => {}
                }
                options.push(Out::Object(fields));
            }
            let mut members = Vec::new();
            members.push(("type".to_owned(), Out::Str("choice")));
            members.push(("name".to_owned(), Out::OwnedStr(question.name.clone())));
            push_instructions(&mut members, &question.instructions, target)?;
            members.push(("choices".to_owned(), Out::Array(options)));
            Ok(Out::Object(members))
        }
        Protocol::GeminiDecisions => {
            if question.choices.len() < 2 || question.choices.len() > 255 {
                return Err(CodecError::unsupported());
            }
            let mut sorted: Vec<&ChoiceOption> = question.choices.iter().collect();
            sorted.sort_by(|a, b| choice_key(a).as_bytes().cmp(choice_key(b).as_bytes()));
            let mut criteria = Vec::with_capacity(sorted.len());
            for option in sorted {
                let key = match &option.value {
                    ChoiceValue::Text(text) => {
                        validate_gemini_option_id(question.ordinal, text)?;
                        text.clone()
                    }
                    ChoiceValue::Bool(_) => {
                        return Err(CodecError::unsupported().explain(format!(
                            "{} field \"criteria\" cannot coerce a boolean option to a string key",
                            subject(Some(question.ordinal))
                        )))
                    }
                };
                let value = match &option.description {
                    Some(CriterionValue::Text(text)) => Out::OwnedStr(text.clone()),
                    Some(CriterionValue::Raw(_)) | Some(CriterionValue::Null) => {
                        return Err(CodecError::unsupported().explain(format!(
                            "{} field \"criteria\" descriptions must be strings on gemini-decisions",
                            subject(Some(question.ordinal))
                        )))
                    }
                    None => Out::OwnedStr(key.clone()),
                };
                criteria.push((key, value));
            }
            let mut members = Vec::new();
            members.push(("type".to_owned(), Out::Str("choice")));
            push_instructions(&mut members, &question.instructions, target)?;
            members.push(("criteria".to_owned(), Out::Object(criteria)));
            Ok(Out::Object(members))
        }
    }
}

fn choice_key(option: &ChoiceOption) -> &str {
    match &option.value {
        ChoiceValue::Text(text) => text,
        ChoiceValue::Bool(true) => "true",
        ChoiceValue::Bool(false) => "false",
    }
}

fn emit_score(question: &Question, target: &TargetRoute<'_>) -> Result<Out<'static>, CodecError> {
    let (field, limit, max) = match target.protocol {
        Protocol::SystemOne => ("criteria", "1-10", 10),
        Protocol::OpenAiDecisions => ("levels", "2-10", 10),
        Protocol::GeminiDecisions => ("criteria", "2-255", 255),
        Protocol::OpenRouterDecisions => ("criteria", "1-255", 255),
    };
    if question.score.is_empty() || question.score.len() > max {
        return Err(unsupported_count_error(
            Some(question.ordinal),
            field,
            limit,
            question.score.len(),
        ));
    }
    for entry in &question.score {
        if entry.has_description {
            return Err(CodecError::unsupported().explain(format!(
                "{} field \"levels\" descriptions cannot be flattened into {}",
                subject(Some(question.ordinal)),
                field
            )));
        }
    }
    match target.protocol {
        Protocol::SystemOne | Protocol::OpenRouterDecisions => {
            let mut entries = Vec::with_capacity(question.score.len());
            for entry in &question.score {
                if let Some(text) = &entry.text {
                    entries.push(Out::OwnedStr(text.clone()));
                } else if let Some(raw) = &entry.raw {
                    if !target.capabilities.structured {
                        return Err(CodecError::unsupported());
                    }
                    entries.push(Out::OwnedRaw(raw.clone()));
                } else {
                    return Err(CodecError::invalid_body());
                }
            }
            let mut members = Vec::new();
            members.push(("type".to_owned(), Out::Str("score")));
            push_instructions(&mut members, &question.instructions, target)?;
            members.push(("criteria".to_owned(), Out::Array(entries)));
            Ok(Out::Object(members))
        }
        Protocol::OpenAiDecisions => {
            let mut levels = Vec::with_capacity(question.score.len());
            for entry in &question.score {
                let text = entry.text.as_ref().ok_or_else(|| {
                    CodecError::unsupported().explain(format!(
                        "{} field \"levels\" must use plain string labels on openai-decisions",
                        subject(Some(question.ordinal))
                    ))
                })?;
                levels.push(Out::Object(vec![(
                    "label".to_owned(),
                    Out::OwnedStr(text.clone()),
                )]));
            }
            let mut members = Vec::new();
            members.push(("type".to_owned(), Out::Str("score")));
            members.push(("name".to_owned(), Out::OwnedStr(question.name.clone())));
            push_instructions(&mut members, &question.instructions, target)?;
            members.push(("levels".to_owned(), Out::Array(levels)));
            Ok(Out::Object(members))
        }
        Protocol::GeminiDecisions => {
            let mut entries = Vec::with_capacity(question.score.len());
            for entry in &question.score {
                let text = entry.text.as_ref().ok_or_else(|| {
                    CodecError::unsupported().explain(format!(
                        "{} field \"criteria\" must use plain string rubric entries on gemini-decisions",
                        subject(Some(question.ordinal))
                    ))
                })?;
                if text.is_empty() {
                    return Err(CodecError::unsupported().explain(format!(
                        "{} field \"criteria\" entries must not be empty",
                        subject(Some(question.ordinal))
                    )));
                }
                entries.push(Out::OwnedStr(text.clone()));
            }
            let mut members = Vec::new();
            members.push(("type".to_owned(), Out::Str("score")));
            push_instructions(&mut members, &question.instructions, target)?;
            members.push(("criteria".to_owned(), Out::Array(entries)));
            Ok(Out::Object(members))
        }
    }
}

fn emit_box(question: &Question, target: &TargetRoute<'_>) -> Result<Out<'static>, CodecError> {
    if !target.capabilities.boxes
        || !matches!(
            target.protocol,
            Protocol::SystemOne | Protocol::OpenRouterDecisions
        )
    {
        return Err(CodecError::unsupported().explain(format!(
            "{} field \"type\" is \"box\", which requires an explicit box-capable target",
            subject(Some(question.ordinal))
        )));
    }
    let mut members = Vec::new();
    members.push(("type".to_owned(), Out::Str("box")));
    push_instructions(&mut members, &question.instructions, target)?;
    Ok(Out::Object(members))
}

fn push_instructions(
    members: &mut Vec<(String, Out<'static>)>,
    instructions: &Option<Instructions>,
    target: &TargetRoute<'_>,
) -> Result<(), CodecError> {
    match instructions {
        None => Ok(()),
        Some(Instructions::Text(text)) => {
            members.push(("instructions".to_owned(), Out::OwnedStr(text.clone())));
            Ok(())
        }
        Some(Instructions::Raw(raw)) => {
            if !target.capabilities.structured {
                return Err(CodecError::unsupported()
                    .explain("structured instructions require an explicitly capable target"));
            }
            members.push(("instructions".to_owned(), Out::OwnedRaw(raw.clone())));
            Ok(())
        }
    }
}

fn expect_object(node: &Node) -> Result<&Node, CodecError> {
    if node.as_object().is_none() {
        return Err(CodecError::invalid_body().explain("request body must be one JSON object"));
    }
    Ok(node)
}

fn required_string<'a>(root: &'a Node, key: &str) -> Result<&'a str, CodecError> {
    root.get(key).and_then(Node::as_str).ok_or_else(|| {
        CodecError::invalid_body().explain(format!(
            "request field \"{key}\" is required and must be a JSON string"
        ))
    })
}

fn missing_field(field: &'static str) -> CodecError {
    CodecError::invalid_body().explain(format!("request field \"{field}\" is required"))
}

/// A diagnostic subject is either a one-based source question ordinal or the
/// whole request. It never repeats a client, overlay or upstream label, so
/// private configuration cannot leak into a client-facing message.
pub(crate) fn subject(ordinal: Option<usize>) -> String {
    match ordinal {
        Some(ordinal) => format!("question {ordinal}"),
        None => "request".to_owned(),
    }
}

fn count_error(ordinal: Option<usize>, field: &str, limit: &str, got: usize) -> CodecError {
    CodecError::invalid_body().explain(format!(
        "{} field \"{field}\" must have {limit} entries (got {got})",
        subject(ordinal)
    ))
}

/// A source value that is valid on its own wire but exceeds the selected
/// target's documented limit is a representability failure, not a malformed
/// request.
fn unsupported_count_error(
    ordinal: Option<usize>,
    field: &str,
    limit: &str,
    got: usize,
) -> CodecError {
    CodecError::unsupported().explain(format!(
        "{} field \"{field}\" must have {limit} entries (got {got})",
        subject(ordinal)
    ))
}

fn unique_error(ordinal: Option<usize>, field: &str) -> CodecError {
    CodecError::invalid_body().explain(format!(
        "{} field \"{field}\" values must be unique",
        subject(ordinal)
    ))
}

fn question_name_error(ordinal: usize) -> CodecError {
    CodecError::invalid_body().explain(format!(
        "{} field \"name\" must be 1-64 ASCII characters from [A-Za-z0-9_-]",
        subject(Some(ordinal))
    ))
}

fn reject_unknown(root: &Node, allowed: &[&str]) -> Result<(), CodecError> {
    let members = root.entries().ok_or_else(CodecError::invalid_body)?;
    for (name, _) in members {
        if !allowed.contains(&name.as_str()) {
            return Err(CodecError::unsupported().explain(
                "request contains a field the selected decision target cannot represent",
            ));
        }
    }
    Ok(())
}

pub(crate) fn validate_cross_wire_name(ordinal: usize, name: &str) -> Result<(), CodecError> {
    if name.is_empty() || name.len() > 64 {
        return Err(question_name_error(ordinal));
    }
    if !name
        .bytes()
        .all(|byte| byte.is_ascii_alphanumeric() || byte == b'_' || byte == b'-')
    {
        return Err(question_name_error(ordinal));
    }
    Ok(())
}

fn validate_gemini_option_id(ordinal: usize, value: &str) -> Result<(), CodecError> {
    let error = || {
        CodecError::invalid_body().explain(format!(
            "{} field \"criteria\" option IDs must be 1-128 characters, at most 512 UTF-8 bytes, with no control characters or whitespace",
            subject(Some(ordinal))
        ))
    };
    let count = value.chars().count();
    if count == 0 || count > 128 || value.len() > 512 {
        return Err(error());
    }
    if value.chars().any(|ch| ch.is_control()) {
        return Err(error());
    }
    if value.trim() != value || value.chars().any(char::is_whitespace) {
        return Err(error());
    }
    Ok(())
}

fn parse_image_data_url(url: &str) -> Result<ImageValue, CodecError> {
    let (format, prefix) = if let Some(rest) = url.strip_prefix("data:image/png;base64,") {
        (ImageFormat::Png, rest)
    } else if let Some(rest) = url.strip_prefix("data:image/jpeg;base64,") {
        (ImageFormat::Jpeg, rest)
    } else {
        return Err(CodecError::unsupported());
    };
    validate_image_bytes(format, prefix)?;
    Ok(ImageValue {
        format,
        base64: prefix.to_owned(),
    })
}

fn validate_image_bytes(format: ImageFormat, base64: &str) -> Result<(), CodecError> {
    let bytes = decode_base64(base64).ok_or_else(CodecError::invalid_body)?;
    match format {
        ImageFormat::Png => {
            if !bytes.starts_with(&[0x89, b'P', b'N', b'G', 0x0D, 0x0A, 0x1A, 0x0A]) {
                return Err(CodecError::invalid_body());
            }
        }
        ImageFormat::Jpeg => {
            if !bytes.starts_with(&[0xFF, 0xD8, 0xFF]) {
                return Err(CodecError::invalid_body());
            }
        }
    }
    Ok(())
}

fn decode_base64(value: &str) -> Option<Vec<u8>> {
    let bytes = value.as_bytes();
    if bytes.is_empty() || !bytes.len().is_multiple_of(4) {
        return None;
    }
    let mut out = Vec::with_capacity(bytes.len() / 4 * 3);
    let mut index = 0;
    while index < bytes.len() {
        let chunk = &bytes[index..index + 4];
        let mut values = [0u8; 4];
        let mut padding = 0;
        for (position, byte) in chunk.iter().enumerate() {
            values[position] = match byte {
                b'A'..=b'Z' => byte - b'A',
                b'a'..=b'z' => byte - b'a' + 26,
                b'0'..=b'9' => byte - b'0' + 52,
                b'+' => 62,
                b'/' => 63,
                b'=' => {
                    if position < 2 {
                        return None;
                    }
                    padding += 1;
                    0
                }
                _ => return None,
            };
        }
        if padding > 2 {
            return None;
        }
        if padding > 0 && index + 4 != bytes.len() {
            return None;
        }
        out.push((values[0] << 2) | (values[1] >> 4));
        if padding < 2 {
            out.push((values[1] << 4) | (values[2] >> 2));
        }
        if padding < 1 {
            out.push((values[2] << 6) | values[3]);
        }
        index += 4;
    }
    Some(out)
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::model::{Capabilities, ErrorCode};

    fn target<'a>(
        protocol: Protocol,
        model: &'a str,
        capabilities: Capabilities,
    ) -> TargetRoute<'a> {
        TargetRoute {
            protocol,
            model,
            capabilities,
        }
    }

    #[test]
    fn native_system_one_assets_require_a_granted_image_capability() {
        let body = br#"{"model":"build","state":"asset_id","questions":{"check":{"type":"noul","instructions":"Check it"}},"assets":{"asset_id":{"type":"image","format":"png","data_base64":"AAAA"}}}"#;
        let denied = target(Protocol::SystemOne, "jev-latest", Capabilities::default());
        let err = translate_request(Protocol::SystemOne, body, &denied).unwrap_err();
        assert_eq!(err.status, 400);
        assert_eq!(err.code, ErrorCode::UnsupportedFeature);

        let granted = target(
            Protocol::SystemOne,
            "jev-latest",
            Capabilities {
                images: true,
                ..Capabilities::default()
            },
        );
        let translated = translate_request(Protocol::SystemOne, body, &granted).unwrap();
        assert!(translated.danger_zone_images);
        assert!(translated
            .body
            .windows(br#""assets":{"asset_id""#.len())
            .any(|window| window == br#""assets":{"asset_id""#));
    }

    #[test]
    fn native_system_one_box_requires_a_granted_box_capability() {
        let body = br#"{"model":"build","state":"evidence","questions":{"location":{"type":"box","instructions":"Locate it"}}}"#;
        let denied = target(Protocol::SystemOne, "jev-latest", Capabilities::default());
        let err = translate_request(Protocol::SystemOne, body, &denied).unwrap_err();
        assert_eq!(err.status, 400);
        assert_eq!(err.code, ErrorCode::UnsupportedFeature);

        let granted = target(
            Protocol::SystemOne,
            "jev-latest",
            Capabilities {
                boxes: true,
                ..Capabilities::default()
            },
        );
        assert!(translate_request(Protocol::SystemOne, body, &granted).is_ok());
    }

    #[test]
    fn native_choice_requires_a_non_empty_criteria_map() {
        let missing = br#"{"model":"build","state":"evidence","questions":{"team":{"type":"choice","instructions":"Which team?"}}}"#;
        let empty = br#"{"model":"build","state":"evidence","questions":{"team":{"type":"choice","instructions":"Which team?","criteria":{}}}}"#;
        let route = target(Protocol::SystemOne, "jev-latest", Capabilities::default());
        for body in [missing.as_slice(), empty.as_slice()] {
            let err = translate_request(Protocol::SystemOne, body, &route).unwrap_err();
            assert_eq!(err.status, 400);
            assert_eq!(err.code, ErrorCode::InvalidBody);
        }
    }

    #[test]
    fn native_score_requires_an_ordered_criteria_array() {
        for protocol in [Protocol::SystemOne, Protocol::OpenRouterDecisions] {
            let route = TargetRoute::new(protocol, "wire-model");
            for criteria in [
                "",
                r#","criteria":{}"#,
                r#","criteria":[]"#,
                r#","criteria":[null]"#,
            ] {
                let body = format!(
                    r#"{{"model":"build","state":"evidence","questions":{{"rating":{{"type":"score"{criteria}}}}}}}"#
                );
                let error = translate_request(protocol, body.as_bytes(), &route).unwrap_err();
                assert_eq!(error.status, 400);
                assert_eq!(error.code, ErrorCode::InvalidBody);
                // The diagnostic names the question, field and limit without
                // ever repeating the rejected criteria shape.
                let diagnostic = error.diagnostic.unwrap_or_default();
                let limit = if protocol == Protocol::SystemOne {
                    "1-10"
                } else {
                    "at least 1"
                };
                assert!(
                    diagnostic.contains("question 1")
                        && diagnostic.contains("field \"criteria\"")
                        && diagnostic.contains(limit),
                    "{diagnostic:?} limit={limit:?} protocol={protocol:?}"
                );
            }
        }
    }

    #[test]
    fn native_system_one_score_respects_its_rubric_width() {
        let body = br#"{"model":"build","state":"evidence","questions":{"rating":{"type":"score","criteria":["a","b","c","d","e","f","g","h","i","j","k"]}}}"#;
        let route = TargetRoute::new(Protocol::SystemOne, "wire-model");
        let error = translate_request(Protocol::SystemOne, body, &route).unwrap_err();
        assert_eq!(error.status, 400);
        assert_eq!(error.code, ErrorCode::InvalidBody);
        assert_eq!(
            error.diagnostic.as_deref(),
            Some("question 1 field \"criteria\" must have 1-10 entries (got 11)")
        );
    }

    #[test]
    fn native_openai_rejects_fields_outside_the_decision_envelope() {
        let body = br#"{"model":"build","input":"evidence","questions":[{"type":"predicate","name":"check","instructions":"Check it"}],"tools":[]}"#;
        let route = TargetRoute::new(Protocol::OpenAiDecisions, "wire-model");
        let error = translate_request(Protocol::OpenAiDecisions, body, &route).unwrap_err();
        assert_eq!(error.status, 400);
        assert_eq!(error.code, ErrorCode::UnsupportedFeature);
        assert!(error.diagnostic.is_some());
    }

    #[test]
    fn native_openai_rejects_streaming_controls() {
        let body = br#"{"model":"build","input":"evidence","questions":[{"type":"predicate","name":"check","instructions":"Check it"}],"stream_options":{"include_usage":true}}"#;
        let route = target(
            Protocol::OpenAiDecisions,
            "gpt-6-luna",
            Capabilities::default(),
        );
        let err = translate_request(Protocol::OpenAiDecisions, body, &route).unwrap_err();
        assert_eq!(err.status, 400);
        assert_eq!(err.code, ErrorCode::UnsupportedFeature);
    }

    #[test]
    fn base64_rejects_bad_padding() {
        assert!(decode_base64("aGVsbG8=").is_some());
        assert!(decode_base64("aGVsbG8").is_none());
        assert!(decode_base64("====").is_none());
    }

    #[test]
    fn openai_ingress_preflights_usage_against_the_selected_schema() {
        let body = br#"{"model":"build","input":"evidence","questions":[{"type":"predicate","name":"check","instructions":"Check it"}]}"#;
        for (upstream, missing) in [
            (
                Protocol::SystemOne,
                &[
                    "total_tokens",
                    "input_tokens_details.cached_tokens",
                    "input_tokens_details.cache_write_tokens",
                    "output_tokens_details.reasoning_tokens",
                ][..],
            ),
            (
                Protocol::GeminiDecisions,
                &["input_tokens_details.cache_write_tokens"][..],
            ),
            (
                Protocol::OpenRouterDecisions,
                &[
                    "total_tokens",
                    "input_tokens_details.cache_write_tokens",
                    "output_tokens_details.reasoning_tokens",
                ][..],
            ),
        ] {
            let route = TargetRoute::new(upstream, "wire-model");
            let error = translate_request(Protocol::OpenAiDecisions, body, &route).unwrap_err();
            assert_eq!(error.status, 400);
            assert_eq!(error.code, ErrorCode::UnsupportedFeature);
            let diagnostic = error.diagnostic.unwrap_or_default();
            for field in missing {
                assert!(diagnostic.contains(field), "{diagnostic} missing {field}");
            }
            assert!(diagnostic.contains("before any upstream send"));
        }
        // The same-wire OpenAI pair is the only one whose response schema can
        // express every required counter.
        assert!(translate_request(
            Protocol::OpenAiDecisions,
            body,
            &TargetRoute::new(Protocol::OpenAiDecisions, "gpt-6-luna"),
        )
        .is_ok());
    }

    #[test]
    fn preflight_diagnostics_name_the_question_field_and_limit() {
        let choice = br#"{"model":"build","state":"evidence","questions":{"team":{"type":"choice","instructions":"Which team?","criteria":{"billing":"Payments"}}}}"#;
        let error = translate_request(
            Protocol::SystemOne,
            choice,
            &TargetRoute::new(Protocol::OpenAiDecisions, "gpt-6-luna"),
        )
        .unwrap_err();
        assert_eq!(
            error.diagnostic.as_deref(),
            Some("question 1 field \"choices\" must have 2-255 entries (got 1)")
        );

        let score = br#"{"model":"build","input":"evidence","questions":{"severity":{"type":"score","instructions":"Rate it","criteria":["0","1","2","3","4","5","6","7","8","9","10"]}}}"#;
        let error = translate_request(
            Protocol::GeminiDecisions,
            score,
            &TargetRoute::new(Protocol::SystemOne, "jev-latest"),
        )
        .unwrap_err();
        assert_eq!(
            error.diagnostic.as_deref(),
            Some("question 1 field \"criteria\" must have 1-10 entries (got 11)")
        );

        let name = br#"{"model":"build","state":"evidence","questions":{" damaged.bad ":{"type":"noul","instructions":"Is it damaged?"}}}"#;
        let error = translate_request(
            Protocol::SystemOne,
            name,
            &TargetRoute::new(Protocol::GeminiDecisions, "gemini-decision-1"),
        )
        .unwrap_err();
        assert_eq!(
            error.diagnostic.as_deref(),
            Some("question 1 field \"name\" must be 1-64 ASCII characters from [A-Za-z0-9_-]")
        );
        assert!(!error.diagnostic.unwrap_or_default().contains("damaged"));
    }
}
