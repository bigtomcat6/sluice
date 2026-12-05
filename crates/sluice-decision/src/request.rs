//! Request translation between the four decision wires.

use crate::json::{JsonDoc, Node, NodeKind, Out};
use crate::model::{CodecError, Protocol, TargetRoute, TranslatedRequest};

const OPENAI_REQUEST_FIELDS: &[&str] = &[
    "model",
    "input",
    "questions",
    "prompt_cache_key",
    "prompt_cache_options",
    "safety_identifier",
];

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
    let doc = JsonDoc::parse(body).map_err(|_| CodecError::invalid_json())?;
    let root = expect_object(doc.root())?;
    // Decisions are one complete JSON document; no wire accepts a stream
    // control, including native OpenAI `stream_options`.
    if root.contains("stream") || root.contains("stream_options") {
        return Err(CodecError::unsupported());
    }
    let model = required_string(root, "model")?;
    if model.is_empty() {
        return Err(CodecError::invalid_body());
    }
    if source == target.protocol {
        return same_wire_request(&doc, root, target);
    }
    let parsed = parse_portable(source, &doc, root)?;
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
                return Err(CodecError::invalid_body());
            }
            let questions = root
                .get("questions")
                .and_then(Node::as_array)
                .ok_or_else(CodecError::invalid_body)?;
            if questions.is_empty() || questions.len() > 400 {
                return Err(CodecError::invalid_body());
            }
            Ok(())
        }
        Protocol::GeminiDecisions => {
            reject_unknown(root, &["model", "input", "questions"])?;
            if root.get("input").is_none() {
                return Err(CodecError::invalid_body());
            }
            let questions = root
                .get("questions")
                .and_then(Node::as_object)
                .ok_or_else(CodecError::invalid_body)?;
            if questions.is_empty() {
                return Err(CodecError::invalid_body());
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
    let state = root.get("state").ok_or_else(CodecError::invalid_body)?;
    if !matches!(
        state.kind(),
        NodeKind::String(_) | NodeKind::Object(_) | NodeKind::Array(_)
    ) {
        return Err(CodecError::invalid_body());
    }
    if root.contains("assets") && !target.capabilities.images {
        return Err(CodecError::unsupported());
    }
    let questions = root
        .get("questions")
        .and_then(Node::as_object)
        .ok_or_else(CodecError::invalid_body)?;
    if questions.is_empty() {
        return Err(CodecError::invalid_body());
    }
    for (_, question) in questions {
        let question = question.as_object().ok_or_else(CodecError::invalid_body)?;
        let mut kind = None;
        let mut criteria = None;
        for (name, value) in question {
            match name.as_str() {
                "type" => kind = Some(value.as_str().unwrap_or("")),
                "instructions" => {}
                "criteria" => criteria = Some(value),
                _ => return Err(CodecError::unsupported()),
            }
        }
        match kind {
            Some("noul") => {}
            Some("score") => {
                let criteria = criteria
                    .and_then(Node::as_array)
                    .ok_or_else(CodecError::invalid_body)?;
                if criteria.is_empty()
                    || (target.protocol == Protocol::SystemOne && criteria.len() > 10)
                    || criteria.iter().any(|entry| {
                        !matches!(
                            entry.kind(),
                            NodeKind::String(_) | NodeKind::Object(_) | NodeKind::Array(_)
                        )
                    })
                {
                    return Err(CodecError::invalid_body());
                }
            }
            Some("choice") => {
                let criteria = criteria
                    .and_then(Node::as_object)
                    .ok_or_else(CodecError::invalid_body)?;
                if criteria.is_empty() {
                    return Err(CodecError::invalid_body());
                }
            }
            Some("box") => {
                if !target.capabilities.boxes {
                    return Err(CodecError::unsupported());
                }
            }
            Some(_) => return Err(CodecError::unsupported()),
            None => return Err(CodecError::invalid_body()),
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
                return Err(CodecError::unsupported());
            }
        }
    } else {
        reject_unknown(root, &["model", "state", "questions", "assets"])?;
    }

    let state = root.get("state").ok_or_else(CodecError::invalid_body)?;
    let mut evidence = match state.kind() {
        NodeKind::String(value) => Evidence::Text(value.clone()),
        NodeKind::Object(_) => Evidence::Object(doc.raw(state).to_vec()),
        NodeKind::Array(_) => Evidence::Array,
        _ => return Err(CodecError::invalid_body()),
    };

    if let Some(assets) = root.get("assets") {
        evidence = reference_asset(doc, state, assets)?;
    }

    let questions = root
        .get("questions")
        .and_then(Node::as_object)
        .ok_or_else(CodecError::invalid_body)?;
    if questions.is_empty() {
        return Err(CodecError::invalid_body());
    }
    let mut parsed = Vec::with_capacity(questions.len());
    for (name, question) in questions {
        validate_cross_wire_name(name)?;
        parsed.push(parse_map_question(doc, name, question)?);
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
    let text = state.as_str().ok_or_else(CodecError::unsupported)?;
    let assets = assets.as_object().ok_or_else(CodecError::invalid_body)?;
    if assets.len() != 1 {
        return Err(CodecError::unsupported());
    }
    let (name, asset) = &assets[0];
    if name != text {
        return Err(CodecError::unsupported());
    }
    let asset = asset.as_object().ok_or_else(CodecError::invalid_body)?;
    let mut kind = None;
    let mut format = None;
    let mut data = None;
    for (key, value) in asset {
        match key.as_str() {
            "type" => kind = value.as_str(),
            "format" => format = value.as_str(),
            "data_base64" => data = value.as_str(),
            _ => return Err(CodecError::unsupported()),
        }
    }
    if kind != Some("image") {
        return Err(CodecError::unsupported());
    }
    let format = match format {
        Some("png") => ImageFormat::Png,
        Some("jpg" | "jpeg") => ImageFormat::Jpeg,
        _ => return Err(CodecError::invalid_body()),
    };
    let data = data.ok_or_else(CodecError::invalid_body)?;
    validate_image_bytes(format, data)?;
    Ok(Evidence::Image(ImageValue {
        format,
        base64: data.to_owned(),
    }))
}

fn parse_map_question(doc: &JsonDoc<'_>, name: &str, raw: &Node) -> Result<Question, CodecError> {
    let question = raw.as_object().ok_or_else(CodecError::invalid_body)?;
    let mut kind = None;
    let mut instructions = None;
    let mut criteria = None;
    for (key, value) in question {
        match key.as_str() {
            "type" => kind = Some(value.as_str().ok_or_else(CodecError::invalid_body)?),
            "instructions" => instructions = Some(parse_structured_instructions(doc, value)?),
            "criteria" => criteria = Some(value),
            _ => return Err(CodecError::unsupported()),
        }
    }
    let kind = match kind.ok_or_else(CodecError::invalid_body)? {
        "noul" => QuestionKind::Binary,
        "choice" => QuestionKind::Choice,
        "score" => QuestionKind::Score,
        "box" => QuestionKind::Box,
        _ => return Err(CodecError::unsupported()),
    };
    let mut binary = BinaryCriteria::default();
    let mut choices = Vec::new();
    let mut score = Vec::new();
    match kind {
        QuestionKind::Binary => {
            if let Some(criteria) = criteria {
                let members = criteria.as_object().ok_or_else(CodecError::invalid_body)?;
                for (key, value) in members {
                    match key.as_str() {
                        "true" => binary.true_value = Some(parse_criterion(doc, value)?),
                        "false" => binary.false_value = Some(parse_criterion(doc, value)?),
                        _ => return Err(CodecError::unsupported()),
                    }
                }
            }
        }
        QuestionKind::Choice => {
            let criteria = criteria
                .and_then(Node::as_object)
                .ok_or_else(CodecError::invalid_body)?;
            if criteria.is_empty() || criteria.len() > 255 {
                return Err(CodecError::invalid_body());
            }
            for (value, description) in criteria {
                choices.push(ChoiceOption {
                    value: ChoiceValue::Text(value.clone()),
                    description: Some(parse_criterion(doc, description)?),
                });
            }
        }
        QuestionKind::Score => {
            let criteria = criteria
                .and_then(Node::as_array)
                .ok_or_else(CodecError::invalid_body)?;
            if criteria.is_empty() || criteria.len() > 255 {
                return Err(CodecError::invalid_body());
            }
            for entry in criteria {
                score.push(parse_score_entry(doc, entry)?);
            }
        }
        QuestionKind::Box => {
            if criteria.is_some() {
                return Err(CodecError::unsupported());
            }
        }
    }
    Ok(Question {
        name: name.to_owned(),
        kind,
        instructions,
        binary,
        choices,
        score,
    })
}

fn parse_criterion(doc: &JsonDoc<'_>, raw: &Node) -> Result<CriterionValue, CodecError> {
    match raw.kind() {
        NodeKind::String(value) => Ok(CriterionValue::Text(value.clone())),
        NodeKind::Object(_) | NodeKind::Array(_) => Ok(CriterionValue::Raw(doc.raw(raw).to_vec())),
        NodeKind::Null => Ok(CriterionValue::Null),
        _ => Err(CodecError::invalid_body()),
    }
}

fn parse_score_entry(doc: &JsonDoc<'_>, raw: &Node) -> Result<ScoreEntry, CodecError> {
    match raw.kind() {
        NodeKind::String(value) => {
            if value.is_empty() {
                return Err(CodecError::invalid_body());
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
        _ => Err(CodecError::invalid_body()),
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
    let input = root.get("input").ok_or_else(CodecError::invalid_body)?;
    let evidence = parse_gemini_input(input)?;
    let questions = root
        .get("questions")
        .and_then(Node::as_object)
        .ok_or_else(CodecError::invalid_body)?;
    if questions.is_empty() || questions.len() > 1_000 {
        return Err(CodecError::invalid_body());
    }
    let mut parsed = Vec::with_capacity(questions.len());
    for (name, question) in questions {
        validate_cross_wire_name(name)?;
        parsed.push(parse_gemini_question(name, question)?);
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
                return Err(CodecError::unsupported());
            }
            match items[0].kind() {
                NodeKind::String(value) => Ok(Evidence::Text(value.clone())),
                NodeKind::Object(_) => {
                    let item = &items[0];
                    if item.get("type").and_then(Node::as_str) == Some("text") {
                        let text = item
                            .get("text")
                            .and_then(Node::as_str)
                            .ok_or_else(CodecError::invalid_body)?;
                        Ok(Evidence::Text(text.to_owned()))
                    } else {
                        parse_gemini_media(item)
                    }
                }
                _ => Err(CodecError::unsupported()),
            }
        }
        _ => Err(CodecError::invalid_body()),
    }
}

fn parse_gemini_media(raw: &Node) -> Result<Evidence, CodecError> {
    let members = raw.as_object().ok_or_else(CodecError::invalid_body)?;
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
            "resolution" | "processing" => return Err(CodecError::unsupported()),
            _ => return Err(CodecError::unsupported()),
        }
    }
    if uri.is_some() {
        return Err(CodecError::unsupported());
    }
    if kind != Some("image") {
        return Err(CodecError::unsupported());
    }
    let (format, base64) = match mime {
        Some("image/png") => (ImageFormat::Png, data.ok_or_else(CodecError::invalid_body)?),
        Some("image/jpeg") => (
            ImageFormat::Jpeg,
            data.ok_or_else(CodecError::invalid_body)?,
        ),
        _ => return Err(CodecError::invalid_body()),
    };
    validate_image_bytes(format, base64)?;
    Ok(Evidence::Image(ImageValue {
        format,
        base64: base64.to_owned(),
    }))
}

fn parse_gemini_question(name: &str, raw: &Node) -> Result<Question, CodecError> {
    let question = raw.as_object().ok_or_else(CodecError::invalid_body)?;
    let mut kind = None;
    let mut instructions = None;
    let mut criteria = None;
    for (key, value) in question {
        match key.as_str() {
            "type" => kind = Some(value.as_str().ok_or_else(CodecError::invalid_body)?),
            "instructions" => instructions = Some(parse_gemini_instructions(value)?),
            "criteria" => criteria = Some(value),
            _ => return Err(CodecError::unsupported()),
        }
    }
    let kind = match kind.ok_or_else(CodecError::invalid_body)? {
        "noul" => QuestionKind::Binary,
        "choice" => QuestionKind::Choice,
        "score" => QuestionKind::Score,
        _ => return Err(CodecError::unsupported()),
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
                .ok_or_else(CodecError::invalid_body)?;
            if criteria.len() < 2 || criteria.len() > 255 {
                return Err(CodecError::invalid_body());
            }
            for (value, description) in criteria {
                validate_gemini_option_id(value)?;
                let text = description.as_str().ok_or_else(CodecError::unsupported)?;
                choices.push(ChoiceOption {
                    value: ChoiceValue::Text(value.clone()),
                    description: Some(CriterionValue::Text(text.to_owned())),
                });
            }
        }
        QuestionKind::Score => {
            let criteria = criteria
                .and_then(Node::as_array)
                .ok_or_else(CodecError::invalid_body)?;
            if criteria.len() < 2 || criteria.len() > 255 {
                return Err(CodecError::invalid_body());
            }
            for entry in criteria {
                let text = entry.as_str().ok_or_else(CodecError::invalid_body)?;
                if text.is_empty() {
                    return Err(CodecError::invalid_body());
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
            return Err(CodecError::unsupported());
        }
    }
    let input = root.get("input").ok_or_else(CodecError::invalid_body)?;
    let evidence = parse_openai_input(doc, input)?;
    let questions = root
        .get("questions")
        .and_then(Node::as_array)
        .ok_or_else(CodecError::invalid_body)?;
    if questions.is_empty() || questions.len() > 400 {
        return Err(CodecError::invalid_body());
    }
    let mut parsed = Vec::with_capacity(questions.len());
    let mut names = Vec::with_capacity(questions.len());
    for question in questions {
        let q = parse_openai_question(question)?;
        if names.iter().any(|name| name == &q.name) {
            return Err(CodecError::invalid_body());
        }
        names.push(q.name.clone());
        validate_cross_wire_name(&q.name)?;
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
                return Err(CodecError::unsupported());
            }
            let item = items[0].as_object().ok_or_else(CodecError::unsupported)?;
            let mut role = None;
            let mut content = None;
            for (key, value) in item {
                match key.as_str() {
                    "role" => role = value.as_str(),
                    "content" => content = Some(value),
                    _ => return Err(CodecError::unsupported()),
                }
            }
            if role != Some("user") {
                return Err(CodecError::unsupported());
            }
            let content = content.ok_or_else(CodecError::invalid_body)?;
            parse_openai_content(doc, content)
        }
        _ => Err(CodecError::invalid_body()),
    }
}

fn parse_openai_content(doc: &JsonDoc<'_>, content: &Node) -> Result<Evidence, CodecError> {
    if let Some(text) = content.as_str() {
        return Ok(Evidence::Text(text.to_owned()));
    }
    let parts = content.as_array().ok_or_else(CodecError::invalid_body)?;
    if parts.len() != 1 {
        return Err(CodecError::unsupported());
    }
    let part = parts[0].as_object().ok_or_else(CodecError::invalid_body)?;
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
            "prompt_cache_breakpoint" => return Err(CodecError::unsupported()),
            "detail" => return Err(CodecError::unsupported()),
            _ => return Err(CodecError::unsupported()),
        }
    }
    match kind {
        Some("input_text") => Ok(Evidence::Text(
            text.ok_or_else(CodecError::invalid_body)?.to_owned(),
        )),
        Some("input_json") => {
            let data = data.ok_or_else(CodecError::invalid_body)?;
            if data.as_object().is_none() {
                return Err(CodecError::unsupported());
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

fn parse_openai_question(raw: &Node) -> Result<Question, CodecError> {
    let question = raw.as_object().ok_or_else(CodecError::invalid_body)?;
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
            _ => return Err(CodecError::unsupported()),
        }
    }
    let name = name
        .filter(|value| !value.is_empty())
        .ok_or_else(CodecError::invalid_body)?
        .to_owned();
    let kind = match kind.ok_or_else(CodecError::invalid_body)? {
        "predicate" => QuestionKind::Binary,
        "choice" => QuestionKind::Choice,
        "score" => QuestionKind::Score,
        _ => return Err(CodecError::unsupported()),
    };
    let mut parsed = Question {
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
                .ok_or_else(CodecError::invalid_body)?;
            if options.len() < 2 || options.len() > 255 {
                return Err(CodecError::invalid_body());
            }
            let mut seen: Vec<ChoiceValue> = Vec::with_capacity(options.len());
            for option in options {
                let option = option.as_object().ok_or_else(CodecError::invalid_body)?;
                let mut value = None;
                let mut description = None;
                for (key, field) in option {
                    match key.as_str() {
                        "value" => {
                            value = Some(match field.kind() {
                                NodeKind::String(text) => ChoiceValue::Text(text.clone()),
                                NodeKind::Bool(boolean) => ChoiceValue::Bool(*boolean),
                                _ => return Err(CodecError::invalid_body()),
                            })
                        }
                        "description" => {
                            description = Some(CriterionValue::Text(
                                field
                                    .as_str()
                                    .ok_or_else(CodecError::invalid_body)?
                                    .to_owned(),
                            ))
                        }
                        _ => return Err(CodecError::unsupported()),
                    }
                }
                let value = value.ok_or_else(CodecError::invalid_body)?;
                if seen.contains(&value) {
                    return Err(CodecError::invalid_body());
                }
                seen.push(value.clone());
                parsed.choices.push(ChoiceOption { value, description });
            }
        }
        QuestionKind::Score => {
            let entries = levels
                .and_then(Node::as_array)
                .ok_or_else(CodecError::invalid_body)?;
            if entries.len() < 2 || entries.len() > 10 {
                return Err(CodecError::invalid_body());
            }
            for entry in entries {
                let entry = entry.as_object().ok_or_else(CodecError::invalid_body)?;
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
                        _ => return Err(CodecError::unsupported()),
                    }
                }
                let label = label
                    .filter(|value| !value.is_empty())
                    .ok_or_else(CodecError::invalid_body)?;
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
                return Err(CodecError::unsupported());
            }
            Ok((Out::OwnedRaw(raw), None))
        }
        Evidence::Array => Err(CodecError::unsupported()),
        Evidence::Image(image) => {
            if !target.capabilities.images {
                return Err(CodecError::unsupported());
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
        Evidence::Object(_) | Evidence::Array => Err(CodecError::unsupported()),
        Evidence::Image(image) => {
            if !target.capabilities.images {
                return Err(CodecError::unsupported());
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
        Evidence::Array => Err(CodecError::unsupported()),
        Evidence::Image(image) => {
            if !target.capabilities.images {
                return Err(CodecError::unsupported());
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
                return Err(CodecError::invalid_body());
            }
        }
        Protocol::GeminiDecisions => {
            if questions.is_empty() || questions.len() > 1_000 {
                return Err(CodecError::invalid_body());
            }
        }
        Protocol::SystemOne | Protocol::OpenRouterDecisions => {
            if questions.is_empty() {
                return Err(CodecError::invalid_body());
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
                if let Some(value) = &question.binary.true_value {
                    criteria.push(("true_description".to_owned(), emit_gemini_criterion(value)?));
                }
                if let Some(value) = &question.binary.false_value {
                    criteria.push((
                        "false_description".to_owned(),
                        emit_gemini_criterion(value)?,
                    ));
                }
                members.push(("criteria".to_owned(), Out::Object(criteria)));
            }
        }
        Protocol::OpenAiDecisions => {
            if !question.binary.is_empty() {
                return Err(CodecError::unsupported());
            }
            members.push(("type".to_owned(), Out::Str("predicate")));
            members.push(("name".to_owned(), Out::OwnedStr(question.name.clone())));
            push_instructions(&mut members, &question.instructions, target)?;
        }
    }
    Ok(Out::Object(members))
}

fn emit_gemini_criterion(value: &CriterionValue) -> Result<Out<'static>, CodecError> {
    match value {
        CriterionValue::Text(text) => Ok(Out::OwnedStr(text.clone())),
        CriterionValue::Raw(_) | CriterionValue::Null => Err(CodecError::unsupported()),
    }
}

fn emit_criterion(
    value: &CriterionValue,
    target: &TargetRoute<'_>,
) -> Result<Out<'static>, CodecError> {
    match value {
        CriterionValue::Text(text) => Ok(Out::OwnedStr(text.clone())),
        CriterionValue::Raw(raw) => {
            if !target.capabilities.structured {
                return Err(CodecError::unsupported());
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
                    ChoiceValue::Bool(_) => return Err(CodecError::unsupported()),
                };
                let value = match &option.description {
                    Some(description) => emit_criterion(description, target)?,
                    None => Out::Null,
                };
                criteria.push((key, value));
            }
            if question.choices.is_empty() || question.choices.len() > 255 {
                return Err(CodecError::invalid_body());
            }
            let mut members = Vec::new();
            members.push(("type".to_owned(), Out::Str("choice")));
            push_instructions(&mut members, &question.instructions, target)?;
            members.push(("criteria".to_owned(), Out::Object(criteria)));
            Ok(Out::Object(members))
        }
        Protocol::OpenAiDecisions => {
            if question.choices.len() < 2 || question.choices.len() > 255 {
                return Err(CodecError::unsupported());
            }
            let mut sorted: Vec<&ChoiceOption> = question.choices.iter().collect();
            sorted.sort_by(|a, b| choice_key(a).as_bytes().cmp(choice_key(b).as_bytes()));
            let mut options = Vec::with_capacity(sorted.len());
            for option in sorted {
                let value = match &option.value {
                    ChoiceValue::Text(text) => Out::OwnedStr(text.clone()),
                    ChoiceValue::Bool(_) => return Err(CodecError::unsupported()),
                };
                let mut fields = vec![("value".to_owned(), value)];
                match &option.description {
                    Some(CriterionValue::Text(text)) => {
                        fields.push(("description".to_owned(), Out::OwnedStr(text.clone())))
                    }
                    Some(CriterionValue::Raw(_)) | Some(CriterionValue::Null) => {
                        return Err(CodecError::unsupported())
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
                        validate_gemini_option_id(text)?;
                        text.clone()
                    }
                    ChoiceValue::Bool(_) => return Err(CodecError::unsupported()),
                };
                let value = match &option.description {
                    Some(CriterionValue::Text(text)) => Out::OwnedStr(text.clone()),
                    Some(CriterionValue::Raw(_)) | Some(CriterionValue::Null) => {
                        return Err(CodecError::unsupported())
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
    let max = match target.protocol {
        Protocol::SystemOne => 10,
        Protocol::OpenAiDecisions => 10,
        Protocol::GeminiDecisions => 255,
        Protocol::OpenRouterDecisions => 255,
    };
    if question.score.is_empty() || question.score.len() > max {
        return Err(CodecError::unsupported());
    }
    for entry in &question.score {
        if entry.has_description {
            return Err(CodecError::unsupported());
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
            if question.score.len() < 2 {
                return Err(CodecError::unsupported());
            }
            let mut levels = Vec::with_capacity(question.score.len());
            for entry in &question.score {
                let text = entry.text.as_ref().ok_or_else(CodecError::unsupported)?;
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
            if question.score.len() < 2 {
                return Err(CodecError::unsupported());
            }
            let mut entries = Vec::with_capacity(question.score.len());
            for entry in &question.score {
                let text = entry.text.as_ref().ok_or_else(CodecError::unsupported)?;
                if text.is_empty() {
                    return Err(CodecError::unsupported());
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
        return Err(CodecError::unsupported());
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
                return Err(CodecError::unsupported());
            }
            members.push(("instructions".to_owned(), Out::OwnedRaw(raw.clone())));
            Ok(())
        }
    }
}

fn expect_object(node: &Node) -> Result<&Node, CodecError> {
    if node.as_object().is_none() {
        return Err(CodecError::invalid_body());
    }
    Ok(node)
}

fn required_string<'a>(root: &'a Node, key: &str) -> Result<&'a str, CodecError> {
    root.get(key)
        .and_then(Node::as_str)
        .ok_or_else(CodecError::invalid_body)
}

fn reject_unknown(root: &Node, allowed: &[&str]) -> Result<(), CodecError> {
    let members = root.entries().ok_or_else(CodecError::invalid_body)?;
    for (name, _) in members {
        if !allowed.contains(&name.as_str()) {
            return Err(CodecError::unsupported());
        }
    }
    Ok(())
}

pub(crate) fn validate_cross_wire_name(name: &str) -> Result<(), CodecError> {
    if name.is_empty() || name.len() > 64 {
        return Err(CodecError::invalid_body());
    }
    if !name
        .bytes()
        .all(|byte| byte.is_ascii_alphanumeric() || byte == b'_' || byte == b'-')
    {
        return Err(CodecError::invalid_body());
    }
    Ok(())
}

fn validate_gemini_option_id(value: &str) -> Result<(), CodecError> {
    let count = value.chars().count();
    if count == 0 || count > 128 || value.len() > 512 {
        return Err(CodecError::invalid_body());
    }
    if value.chars().any(|ch| ch.is_control()) {
        return Err(CodecError::invalid_body());
    }
    if value.trim() != value || value.chars().any(char::is_whitespace) {
        return Err(CodecError::invalid_body());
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
                assert_eq!(
                    translate_request(protocol, body.as_bytes(), &route).unwrap_err(),
                    CodecError::invalid_body()
                );
            }
        }
    }

    #[test]
    fn native_system_one_score_respects_its_rubric_width() {
        let body = br#"{"model":"build","state":"evidence","questions":{"rating":{"type":"score","criteria":["a","b","c","d","e","f","g","h","i","j","k"]}}}"#;
        let route = TargetRoute::new(Protocol::SystemOne, "wire-model");
        assert_eq!(
            translate_request(Protocol::SystemOne, body, &route).unwrap_err(),
            CodecError::invalid_body()
        );
    }

    #[test]
    fn native_openai_rejects_fields_outside_the_decision_envelope() {
        let body = br#"{"model":"build","input":"evidence","questions":[{"type":"predicate","name":"check","instructions":"Check it"}],"tools":[]}"#;
        let route = TargetRoute::new(Protocol::OpenAiDecisions, "wire-model");
        assert_eq!(
            translate_request(Protocol::OpenAiDecisions, body, &route).unwrap_err(),
            CodecError::unsupported()
        );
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
}
