//! Response translation and answer correlation for the four decision wires.

use crate::error::gemini_prompt_feedback;
use crate::json::{number_text, JsonDoc, Node, NodeKind, Out};
use crate::model::{CodecError, Protocol, TargetRoute, TranslatedResponse, Usage};
use crate::request::{field, subject, ChoiceValue, QuestionKind};

#[derive(Debug, Clone)]
struct ExpectedQuestion {
    name: String,
    /// `None` for a type this crate does not know. Such a question exists only
    /// between equal wires, where its answer is forwarded without being read.
    kind: Option<QuestionKind>,
    choices: Vec<ChoiceValue>,
    /// Ordered score labels; an entry is absent only for a structured rubric.
    score: Vec<Option<String>>,
}

#[derive(Debug, Clone)]
struct Number {
    raw: String,
    value: f64,
}

impl Number {
    fn from_node(doc: &JsonDoc<'_>, node: &Node) -> Result<Self, CodecError> {
        if !node.is_number() {
            return Err(CodecError::upstream_failed());
        }
        let raw = number_text(doc.raw(node));
        let value = raw
            .parse::<f64>()
            .map_err(|_| CodecError::upstream_failed())?;
        if !value.is_finite() {
            return Err(CodecError::upstream_failed());
        }
        Ok(Self { raw, value })
    }

    fn unit(&self) -> Result<(), CodecError> {
        if (0.0..=1.0).contains(&self.value) {
            Ok(())
        } else {
            Err(CodecError::upstream_failed())
        }
    }
}

#[derive(Debug, Clone)]
enum AnswerValue {
    Binary {
        noul: Number,
        confidence: Option<Number>,
    },
    Choice {
        choice: ChoiceValue,
        confidence: Option<Number>,
        probabilities: Option<Vec<(ChoiceValue, Number)>>,
    },
    Score {
        score: Number,
        confidence: Option<Number>,
        probabilities: Option<Vec<ScoreProbability>>,
        legend: Option<Vec<(u64, String)>>,
    },
    Box {
        edges: BoxEdges,
        confidence: Option<Option<Number>>,
    },
    Refusal,
    /// The answer to a question of an unknown type.
    Unread,
}

#[derive(Debug, Clone)]
struct ScoreProbability {
    index: u64,
    label: Option<String>,
    probability: Number,
}

#[derive(Debug, Clone)]
struct BoxEdges {
    top: Number,
    bottom: Number,
    left: Number,
    right: Number,
}

#[derive(Debug, Clone)]
struct ParsedResponse {
    model: Option<String>,
    answers: Vec<(String, AnswerValue)>,
    usage: Usage,
    has_openrouter_id: bool,
    has_openrouter_provider: bool,
    has_openrouter_annotations: bool,
}

pub(crate) fn translate_response(
    upstream: Protocol,
    upstream_body: &[u8],
    client: Protocol,
    client_body: &[u8],
    target: &TargetRoute<'_>,
) -> Result<TranslatedResponse, CodecError> {
    let expected = expected_questions(client, client_body)?;
    if upstream == Protocol::GeminiDecisions && gemini_prompt_feedback(upstream_body) == Some(true)
    {
        return Err(CodecError::content_blocked());
    }
    let doc = JsonDoc::parse(upstream_body).map_err(|_| CodecError::upstream_failed())?;
    let root = doc.root();
    if root.as_object().is_none() {
        return Err(CodecError::upstream_failed());
    }
    if root.get("error").is_some_and(|error| !error.is_null()) {
        return Err(CodecError::upstream_failed());
    }
    if upstream != client && expected.iter().any(|question| question.kind.is_none()) {
        return Err(CodecError::upstream_failed());
    }
    let parsed = parse_upstream(upstream, &doc, root, &expected)?;
    validate_correlation(upstream, client, &expected, &parsed.answers)?;

    if upstream == client {
        return Ok(TranslatedResponse {
            body: upstream_body.to_vec(),
            usage: optional_usage(&parsed.usage),
        });
    }

    // An OpenAI client is served without OpenRouter's own metadata: failing here
    // would discard an answer that was already paid for.
    if upstream == Protocol::OpenRouterDecisions
        && client != Protocol::OpenAiDecisions
        && (parsed.has_openrouter_id
            || parsed.has_openrouter_provider
            || parsed.has_openrouter_annotations)
    {
        return Err(CodecError::upstream_failed());
    }

    let usage = emit_usage(client, &parsed.usage)?;
    let model = response_model(upstream, client, &parsed, target)?;
    let answers = emit_answers(client, &expected, &parsed.answers, target)?;
    let mut members = Vec::new();
    if client != Protocol::GeminiDecisions {
        members.push((
            "model".to_owned(),
            Out::OwnedStr(model.ok_or_else(CodecError::upstream_failed)?),
        ));
    }
    members.push(("answers".to_owned(), answers));
    if let Some(usage) = usage {
        members.push(("usage".to_owned(), usage));
    }
    Ok(TranslatedResponse {
        body: Out::Object(members).to_bytes(),
        usage: optional_usage(&parsed.usage),
    })
}

fn response_model(
    upstream: Protocol,
    client: Protocol,
    parsed: &ParsedResponse,
    target: &TargetRoute<'_>,
) -> Result<Option<String>, CodecError> {
    if let Some(model) = &parsed.model {
        return Ok(Some(model.clone()));
    }
    // Gemini never names the serving model, while OpenAI requires a name. The
    // model that was asked for is the best true answer.
    if upstream == Protocol::GeminiDecisions
        && target.protocol == upstream
        && (target.capabilities.exact_model || client == Protocol::OpenAiDecisions)
        && !target.model.is_empty()
    {
        return Ok(Some(target.model.to_owned()));
    }
    Err(CodecError::upstream_failed())
}

fn expected_questions(
    protocol: Protocol,
    body: &[u8],
) -> Result<Vec<ExpectedQuestion>, CodecError> {
    let doc = JsonDoc::parse(body).map_err(|_| CodecError::upstream_failed())?;
    let root = doc.root();
    if root.as_object().is_none() {
        return Err(CodecError::upstream_failed());
    }
    let questions = root
        .get("questions")
        .ok_or_else(CodecError::upstream_failed)?;
    let mut expected = Vec::new();
    match protocol {
        Protocol::SystemOne | Protocol::OpenRouterDecisions | Protocol::GeminiDecisions => {
            let questions = questions
                .as_object()
                .ok_or_else(CodecError::upstream_failed)?;
            for (name, question) in questions {
                expected.push(expected_map_question(protocol, name, question)?);
            }
        }
        Protocol::OpenAiDecisions => {
            let questions = questions
                .as_array()
                .ok_or_else(CodecError::upstream_failed)?;
            for question in questions {
                expected.push(expected_openai_question(question)?);
            }
        }
    }
    let mut names = Vec::with_capacity(expected.len());
    for question in &expected {
        if names.contains(&question.name) {
            return Err(CodecError::upstream_failed());
        }
        names.push(question.name.clone());
    }
    Ok(expected)
}

fn expected_map_question(
    protocol: Protocol,
    name: &str,
    question: &Node,
) -> Result<ExpectedQuestion, CodecError> {
    if question.as_object().is_none() {
        return Err(CodecError::upstream_failed());
    }
    let kind = kind_from_type(
        protocol,
        question
            .get("type")
            .and_then(Node::as_str)
            .ok_or_else(CodecError::upstream_failed)?,
    );
    let mut choices = Vec::new();
    let mut score = Vec::new();
    match kind {
        None | Some(QuestionKind::Binary | QuestionKind::Box) => {}
        Some(QuestionKind::Choice) => {
            let criteria = question
                .get("criteria")
                .and_then(Node::as_object)
                .ok_or_else(CodecError::upstream_failed)?;
            for (value, _) in criteria {
                choices.push(ChoiceValue::Text(value.clone()));
            }
        }
        Some(QuestionKind::Score) => {
            let criteria = question
                .get("criteria")
                .and_then(Node::as_array)
                .ok_or_else(CodecError::upstream_failed)?;
            for entry in criteria {
                score.push(match entry.kind() {
                    NodeKind::String(text) => Some(text.clone()),
                    _ => None,
                });
            }
        }
    }
    Ok(ExpectedQuestion {
        name: name.to_owned(),
        kind,
        choices,
        score,
    })
}

fn expected_openai_question(question: &Node) -> Result<ExpectedQuestion, CodecError> {
    if question.as_object().is_none() {
        return Err(CodecError::upstream_failed());
    }
    let name = question
        .get("name")
        .and_then(Node::as_str)
        .filter(|name| !name.is_empty())
        .ok_or_else(CodecError::upstream_failed)?
        .to_owned();
    let kind = kind_from_type(
        Protocol::OpenAiDecisions,
        question
            .get("type")
            .and_then(Node::as_str)
            .ok_or_else(CodecError::upstream_failed)?,
    );
    let mut choices = Vec::new();
    let mut score = Vec::new();
    match kind {
        None | Some(QuestionKind::Binary | QuestionKind::Box) => {}
        Some(QuestionKind::Choice) => {
            let options = question
                .get("choices")
                .and_then(Node::as_array)
                .ok_or_else(CodecError::upstream_failed)?;
            for option in options {
                let value = option
                    .get("value")
                    .ok_or_else(CodecError::upstream_failed)?;
                choices.push(match value.kind() {
                    NodeKind::String(text) => ChoiceValue::Text(text.clone()),
                    NodeKind::Bool(boolean) => ChoiceValue::Bool(*boolean),
                    _ => return Err(CodecError::upstream_failed()),
                });
            }
        }
        Some(QuestionKind::Score) => {
            let levels = question
                .get("levels")
                .and_then(Node::as_array)
                .ok_or_else(CodecError::upstream_failed)?;
            for level in levels {
                score.push(level.get("label").and_then(Node::as_str).map(str::to_owned));
            }
        }
    }
    Ok(ExpectedQuestion {
        name,
        kind,
        choices,
        score,
    })
}

fn kind_from_type(protocol: Protocol, value: &str) -> Option<QuestionKind> {
    match value {
        "predicate" if protocol == Protocol::OpenAiDecisions => Some(QuestionKind::Binary),
        "noul" if protocol != Protocol::OpenAiDecisions => Some(QuestionKind::Binary),
        "choice" => Some(QuestionKind::Choice),
        "score" => Some(QuestionKind::Score),
        "box" => Some(QuestionKind::Box),
        _ => None,
    }
}

fn parse_upstream(
    protocol: Protocol,
    doc: &JsonDoc<'_>,
    root: &Node,
    expected: &[ExpectedQuestion],
) -> Result<ParsedResponse, CodecError> {
    let model = root.get("model").and_then(Node::as_str).map(str::to_owned);
    let answers_node = root
        .get("answers")
        .ok_or_else(CodecError::upstream_failed)?;
    let answers = match protocol {
        Protocol::OpenAiDecisions => parse_openai_answers(doc, answers_node, expected)?,
        _ => parse_map_answers(protocol, doc, answers_node, expected)?,
    };
    let usage = root
        .get("usage")
        .map(|usage| parse_usage(doc, protocol, usage))
        .transpose()?
        .unwrap_or_default();
    let has = |key: &str| root.contains(key);
    let cost = root
        .get("usage")
        .and_then(|usage| usage.get("cost"))
        .is_some();
    Ok(ParsedResponse {
        model,
        answers,
        usage,
        has_openrouter_id: has("id"),
        has_openrouter_provider: has("provider"),
        has_openrouter_annotations: has("annotations") || cost,
    })
}

fn parse_map_answers(
    protocol: Protocol,
    doc: &JsonDoc<'_>,
    answers: &Node,
    expected: &[ExpectedQuestion],
) -> Result<Vec<(String, AnswerValue)>, CodecError> {
    let answers = answers
        .as_object()
        .ok_or_else(CodecError::upstream_failed)?;
    if answers.is_empty() {
        return Err(CodecError::upstream_failed());
    }
    let mut parsed = Vec::with_capacity(answers.len());
    for (name, answer) in answers {
        let answer = answer.as_object().ok_or_else(CodecError::upstream_failed)?;
        if is_unread(expected, name) {
            parsed.push((name.clone(), AnswerValue::Unread));
            continue;
        }
        let kind = answer_kind(answer)?;
        let value = match kind {
            "noul" => {
                let noul = answer_number(doc, answer, "noul")?;
                noul.unit()?;
                if protocol == Protocol::GeminiDecisions && !(0.01..=0.99).contains(&noul.value) {
                    return Err(CodecError::upstream_failed());
                }
                let confidence = answer_optional_number(doc, answer, "confidence")?;
                if let Some(confidence) = &confidence {
                    confidence.unit()?;
                }
                AnswerValue::Binary { noul, confidence }
            }
            "choice" => {
                let choice = field(answer, "choice").ok_or_else(CodecError::upstream_failed)?;
                let choice = match choice.kind() {
                    NodeKind::String(text) => ChoiceValue::Text(text.clone()),
                    NodeKind::Bool(boolean) => ChoiceValue::Bool(*boolean),
                    _ => return Err(CodecError::upstream_failed()),
                };
                let confidence = answer_optional_number(doc, answer, "confidence")?;
                if let Some(confidence) = &confidence {
                    confidence.unit()?;
                }
                let probabilities = match field(answer, "probabilities") {
                    Some(value) => Some(parse_choice_map(doc, value)?),
                    None => None,
                };
                AnswerValue::Choice {
                    choice,
                    confidence,
                    probabilities,
                }
            }
            "score" => {
                let score = answer_number(doc, answer, "score")?;
                let confidence = answer_optional_number(doc, answer, "confidence")?;
                if let Some(confidence) = &confidence {
                    confidence.unit()?;
                }
                let probabilities = match field(answer, "probabilities") {
                    Some(value) => Some(parse_score_map(doc, value)?),
                    None => None,
                };
                let legend = match field(answer, "legend") {
                    Some(value) => Some(parse_legend(value)?),
                    None => None,
                };
                AnswerValue::Score {
                    score,
                    confidence,
                    probabilities,
                    legend,
                }
            }
            "box" => {
                let edges = parse_box(doc, answer)?;
                let confidence = match field(answer, "confidence") {
                    None => None,
                    Some(value) if value.is_null() => Some(None),
                    Some(value) => Some(Some(Number::from_node(doc, value)?)),
                };
                AnswerValue::Box { edges, confidence }
            }
            "refusal" => {
                if !matches!(
                    protocol,
                    Protocol::OpenAiDecisions | Protocol::OpenRouterDecisions
                ) {
                    return Err(CodecError::upstream_failed());
                }
                AnswerValue::Refusal
            }
            _ => return Err(CodecError::upstream_failed()),
        };
        parsed.push((name.clone(), value));
    }
    Ok(parsed)
}

fn parse_openai_answers(
    doc: &JsonDoc<'_>,
    answers: &Node,
    expected: &[ExpectedQuestion],
) -> Result<Vec<(String, AnswerValue)>, CodecError> {
    let answers = answers.as_array().ok_or_else(CodecError::upstream_failed)?;
    if answers.is_empty() {
        return Err(CodecError::upstream_failed());
    }
    let mut parsed = Vec::with_capacity(answers.len());
    for answer in answers {
        let answer = answer.as_object().ok_or_else(CodecError::upstream_failed)?;
        let name = field(answer, "name")
            .and_then(Node::as_str)
            .filter(|name| !name.is_empty())
            .ok_or_else(CodecError::upstream_failed)?
            .to_owned();
        if is_unread(expected, &name) {
            parsed.push((name, AnswerValue::Unread));
            continue;
        }
        let kind = answer_kind(answer)?;
        let value = match kind {
            "predicate" => {
                let probability = answer_number(doc, answer, "probability")?;
                probability.unit()?;
                AnswerValue::Binary {
                    noul: probability,
                    confidence: None,
                }
            }
            "choice" => {
                let choice = field(answer, "choice").ok_or_else(CodecError::upstream_failed)?;
                let choice = match choice.kind() {
                    NodeKind::String(text) => ChoiceValue::Text(text.clone()),
                    NodeKind::Bool(boolean) => ChoiceValue::Bool(*boolean),
                    _ => return Err(CodecError::upstream_failed()),
                };
                let confidence = answer_optional_number(doc, answer, "confidence")?;
                if let Some(confidence) = &confidence {
                    confidence.unit()?;
                }
                let probabilities = match field(answer, "probabilities") {
                    Some(value) => Some(parse_openai_choice_array(doc, value)?),
                    None => None,
                };
                AnswerValue::Choice {
                    choice,
                    confidence,
                    probabilities,
                }
            }
            "score" => {
                let score = answer_number(doc, answer, "score")?;
                let confidence = answer_optional_number(doc, answer, "confidence")?;
                if let Some(confidence) = &confidence {
                    confidence.unit()?;
                }
                let probabilities = match field(answer, "probabilities") {
                    Some(value) => Some(parse_openai_score_array(doc, value)?),
                    None => None,
                };
                AnswerValue::Score {
                    score,
                    confidence,
                    probabilities,
                    legend: None,
                }
            }
            "refusal" => AnswerValue::Refusal,
            _ => return Err(CodecError::upstream_failed()),
        };
        parsed.push((name, value));
    }
    Ok(parsed)
}

fn is_unread(expected: &[ExpectedQuestion], name: &str) -> bool {
    expected
        .iter()
        .any(|question| question.kind.is_none() && question.name == name)
}

fn answer_kind(answer: &[(String, Node)]) -> Result<&str, CodecError> {
    answer
        .iter()
        .find_map(|(name, value)| (name == "type").then(|| value.as_str()).flatten())
        .ok_or_else(CodecError::upstream_failed)
}

fn answer_number(
    doc: &JsonDoc<'_>,
    answer: &[(String, Node)],
    key: &str,
) -> Result<Number, CodecError> {
    let value = answer
        .iter()
        .find_map(|(name, value)| (name == key).then_some(value))
        .ok_or_else(CodecError::upstream_failed)?;
    Number::from_node(doc, value)
}

fn answer_optional_number(
    doc: &JsonDoc<'_>,
    answer: &[(String, Node)],
    key: &str,
) -> Result<Option<Number>, CodecError> {
    match answer
        .iter()
        .find_map(|(name, value)| (name == key).then_some(value))
    {
        Some(value) => Ok(Some(Number::from_node(doc, value)?)),
        None => Ok(None),
    }
}

fn parse_choice_map(
    doc: &JsonDoc<'_>,
    value: &Node,
) -> Result<Vec<(ChoiceValue, Number)>, CodecError> {
    let members = value.as_object().ok_or_else(CodecError::upstream_failed)?;
    let mut parsed = Vec::with_capacity(members.len());
    for (name, probability) in members {
        let probability = Number::from_node(doc, probability)?;
        probability.unit()?;
        parsed.push((ChoiceValue::Text(name.clone()), probability));
    }
    Ok(parsed)
}

fn parse_openai_choice_array(
    doc: &JsonDoc<'_>,
    value: &Node,
) -> Result<Vec<(ChoiceValue, Number)>, CodecError> {
    let items = value.as_array().ok_or_else(CodecError::upstream_failed)?;
    let mut parsed = Vec::with_capacity(items.len());
    for item in items {
        let item = item.as_object().ok_or_else(CodecError::upstream_failed)?;
        let value = item
            .iter()
            .find_map(|(name, value)| (name == "value").then_some(value))
            .ok_or_else(CodecError::upstream_failed)?;
        let value = match value.kind() {
            NodeKind::String(text) => ChoiceValue::Text(text.clone()),
            NodeKind::Bool(boolean) => ChoiceValue::Bool(*boolean),
            _ => return Err(CodecError::upstream_failed()),
        };
        let probability = item
            .iter()
            .find_map(|(name, value)| (name == "probability").then_some(value))
            .ok_or_else(CodecError::upstream_failed)?;
        let probability = Number::from_node(doc, probability)?;
        probability.unit()?;
        parsed.push((value, probability));
    }
    Ok(parsed)
}

fn parse_score_map(doc: &JsonDoc<'_>, value: &Node) -> Result<Vec<ScoreProbability>, CodecError> {
    let members = value.as_object().ok_or_else(CodecError::upstream_failed)?;
    let mut parsed = Vec::with_capacity(members.len());
    for (index, probability) in members {
        let index = parse_index(index)?;
        let probability = Number::from_node(doc, probability)?;
        probability.unit()?;
        parsed.push(ScoreProbability {
            index,
            label: None,
            probability,
        });
    }
    parsed.sort_by_key(|entry| entry.index);
    Ok(parsed)
}

fn parse_openai_score_array(
    doc: &JsonDoc<'_>,
    value: &Node,
) -> Result<Vec<ScoreProbability>, CodecError> {
    let items = value.as_array().ok_or_else(CodecError::upstream_failed)?;
    let mut parsed = Vec::with_capacity(items.len());
    for item in items {
        let item = item.as_object().ok_or_else(CodecError::upstream_failed)?;
        let index = item
            .iter()
            .find_map(|(name, value)| (name == "value").then_some(value))
            .ok_or_else(CodecError::upstream_failed)?;
        if !index.is_number() {
            return Err(CodecError::upstream_failed());
        }
        let index = number_text(doc.raw(index))
            .parse::<u64>()
            .map_err(|_| CodecError::upstream_failed())?;
        let label = item
            .iter()
            .find_map(|(name, value)| (name == "label").then(|| value.as_str()).flatten())
            .filter(|label| !label.is_empty())
            .map(str::to_owned)
            .ok_or_else(CodecError::upstream_failed)?;
        let probability = item
            .iter()
            .find_map(|(name, value)| (name == "probability").then_some(value))
            .ok_or_else(CodecError::upstream_failed)?;
        let probability = Number::from_node(doc, probability)?;
        probability.unit()?;
        parsed.push(ScoreProbability {
            index,
            label: Some(label),
            probability,
        });
    }
    parsed.sort_by_key(|entry| entry.index);
    Ok(parsed)
}

fn parse_legend(value: &Node) -> Result<Vec<(u64, String)>, CodecError> {
    let members = value.as_object().ok_or_else(CodecError::upstream_failed)?;
    let mut legend = Vec::with_capacity(members.len());
    for (index, label) in members {
        let index = parse_index(index)?;
        let label = label
            .as_str()
            .filter(|label| !label.is_empty())
            .ok_or_else(CodecError::upstream_failed)?;
        legend.push((index, label.to_owned()));
    }
    legend.sort_by_key(|(index, _)| *index);
    Ok(legend)
}

fn parse_index(value: &str) -> Result<u64, CodecError> {
    if value.is_empty() || !value.bytes().all(|byte| byte.is_ascii_digit()) {
        return Err(CodecError::upstream_failed());
    }
    let index = value
        .parse::<u64>()
        .map_err(|_| CodecError::upstream_failed())?;
    if index.to_string() != value {
        return Err(CodecError::upstream_failed());
    }
    Ok(index)
}

fn parse_box(doc: &JsonDoc<'_>, answer: &[(String, Node)]) -> Result<BoxEdges, CodecError> {
    let box_ = answer
        .iter()
        .find_map(|(name, value)| (name == "box").then_some(value))
        .and_then(Node::as_object)
        .ok_or_else(CodecError::upstream_failed)?;
    let mut edges = std::collections::BTreeMap::new();
    for (name, value) in box_ {
        if !matches!(name.as_str(), "top" | "bottom" | "left" | "right") {
            return Err(CodecError::upstream_failed());
        }
        edges.insert(name.clone(), Number::from_node(doc, value)?);
    }
    let mut take = |name: &str| edges.remove(name).ok_or_else(CodecError::upstream_failed);
    Ok(BoxEdges {
        top: take("top")?,
        bottom: take("bottom")?,
        left: take("left")?,
        right: take("right")?,
    })
}

fn validate_correlation(
    upstream: Protocol,
    client: Protocol,
    expected: &[ExpectedQuestion],
    answers: &[(String, AnswerValue)],
) -> Result<(), CodecError> {
    if answers.len() != expected.len() {
        return Err(CodecError::upstream_failed().explain(format!(
            "upstream returned {} answers for {} sent questions",
            answers.len(),
            expected.len()
        )));
    }
    // OpenAI answers are an ordered array. Its order is the order of the
    // questions actually sent: native OpenAI keeps the ingress order, while a
    // map ingress is emitted as a byte-sorted question array.
    if upstream == Protocol::OpenAiDecisions {
        let mut order: Vec<_> = expected.iter().enumerate().collect();
        if client != Protocol::OpenAiDecisions {
            order.sort_by(|(_, left), (_, right)| left.name.as_bytes().cmp(right.name.as_bytes()));
        }
        for ((index, question), (name, _)) in order.into_iter().zip(answers) {
            if question.name != *name {
                return Err(CodecError::upstream_failed().explain(format!(
                    "upstream answer order differs from the sent order for {}",
                    subject(Some(index + 1))
                )));
            }
        }
    }
    let mut seen = Vec::with_capacity(answers.len());
    for (name, answer) in answers {
        if seen.contains(name) {
            return Err(CodecError::upstream_failed()
                .explain("upstream answers contain a duplicate question name"));
        }
        seen.push(name.clone());
        let (index, expectation) = expected
            .iter()
            .enumerate()
            .find(|(_, question)| &question.name == name)
            .ok_or_else(|| {
                CodecError::upstream_failed()
                    .explain("upstream answers contain a question name that was not asked")
            })?;
        match answer {
            AnswerValue::Refusal | AnswerValue::Unread => {}
            AnswerValue::Binary { .. } => {
                if expectation.kind != Some(QuestionKind::Binary) {
                    return Err(CodecError::upstream_failed().explain(format!(
                        "{} answer type does not match the sent question",
                        subject(Some(index + 1))
                    )));
                }
            }
            AnswerValue::Choice {
                choice,
                probabilities,
                ..
            } => {
                if expectation.kind != Some(QuestionKind::Choice) {
                    return Err(CodecError::upstream_failed().explain(format!(
                        "{} answer type does not match the sent question",
                        subject(Some(index + 1))
                    )));
                }
                if !expectation.choices.contains(choice) {
                    return Err(CodecError::upstream_failed().explain(format!(
                        "{} field \"choice\" is not one of the sent option IDs",
                        subject(Some(index + 1))
                    )));
                }
                if let Some(probabilities) = probabilities {
                    validate_choice_distribution(&expectation.choices, probabilities)?;
                }
            }
            AnswerValue::Score {
                probabilities,
                legend,
                ..
            } => {
                if expectation.kind != Some(QuestionKind::Score) {
                    return Err(CodecError::upstream_failed());
                }
                if let Some(probabilities) = probabilities {
                    validate_score_distribution(expectation, probabilities)?;
                }
                if let Some(legend) = legend {
                    validate_legend(expectation, legend)?;
                }
            }
            AnswerValue::Box { .. } => {
                if expectation.kind != Some(QuestionKind::Box) {
                    return Err(CodecError::upstream_failed());
                }
            }
        }
    }
    Ok(())
}

fn validate_choice_distribution(
    expected: &[ChoiceValue],
    actual: &[(ChoiceValue, Number)],
) -> Result<(), CodecError> {
    if actual.len() != expected.len() {
        return Err(CodecError::upstream_failed());
    }
    let mut seen = Vec::with_capacity(actual.len());
    for (value, _) in actual {
        if !expected.contains(value) || seen.contains(value) {
            return Err(CodecError::upstream_failed());
        }
        seen.push(value.clone());
    }
    Ok(())
}

fn validate_score_distribution(
    expectation: &ExpectedQuestion,
    actual: &[ScoreProbability],
) -> Result<(), CodecError> {
    if actual.len() != expectation.score.len() {
        return Err(CodecError::upstream_failed());
    }
    for (position, entry) in actual.iter().enumerate() {
        if entry.index != position as u64 {
            return Err(CodecError::upstream_failed());
        }
        if let (Some(expected), Some(label)) = (&expectation.score[position], &entry.label) {
            if expected != label {
                return Err(CodecError::upstream_failed());
            }
        }
    }
    Ok(())
}

fn validate_legend(
    expectation: &ExpectedQuestion,
    legend: &[(u64, String)],
) -> Result<(), CodecError> {
    if legend.len() != expectation.score.len() {
        return Err(CodecError::upstream_failed());
    }
    for (position, (index, label)) in legend.iter().enumerate() {
        if *index != position as u64 {
            return Err(CodecError::upstream_failed());
        }
        if let Some(expected) = &expectation.score[position] {
            if expected != label {
                return Err(CodecError::upstream_failed());
            }
        }
    }
    Ok(())
}

fn emit_answers(
    client: Protocol,
    expected: &[ExpectedQuestion],
    answers: &[(String, AnswerValue)],
    target: &TargetRoute<'_>,
) -> Result<Out<'static>, CodecError> {
    match client {
        Protocol::OpenAiDecisions => {
            let mut items = Vec::with_capacity(expected.len());
            for question in expected {
                let answer = answers
                    .iter()
                    .find_map(|(name, answer)| (name == &question.name).then_some(answer))
                    .ok_or_else(CodecError::upstream_failed)?;
                items.push(emit_answer(client, question, answer, target)?);
            }
            Ok(Out::Array(items))
        }
        _ => {
            let mut members = Vec::with_capacity(expected.len());
            let mut sorted: Vec<&ExpectedQuestion> = expected.iter().collect();
            sorted.sort_by(|a, b| a.name.as_bytes().cmp(b.name.as_bytes()));
            for question in sorted {
                let answer = answers
                    .iter()
                    .find_map(|(name, answer)| (name == &question.name).then_some(answer))
                    .ok_or_else(CodecError::upstream_failed)?;
                members.push((
                    question.name.clone(),
                    emit_answer(client, question, answer, target)?,
                ));
            }
            Ok(Out::Object(members))
        }
    }
}

fn emit_answer(
    client: Protocol,
    question: &ExpectedQuestion,
    answer: &AnswerValue,
    target: &TargetRoute<'_>,
) -> Result<Out<'static>, CodecError> {
    match answer {
        AnswerValue::Refusal => {
            if !matches!(
                client,
                Protocol::OpenAiDecisions | Protocol::OpenRouterDecisions
            ) {
                return Err(CodecError::content_blocked());
            }
            let mut members = Vec::new();
            if client == Protocol::OpenAiDecisions {
                members.push(("name".to_owned(), Out::OwnedStr(question.name.clone())));
            }
            members.push(("type".to_owned(), Out::Str("refusal")));
            Ok(Out::Object(members))
        }
        AnswerValue::Binary { noul, confidence } => {
            let mut members = Vec::new();
            match client {
                Protocol::SystemOne => {
                    reject_non_redundant_confidence(noul, confidence)?;
                    members.push(("type".to_owned(), Out::Str("noul")));
                    members.push(("noul".to_owned(), Out::Number(noul.raw.clone())));
                }
                Protocol::OpenRouterDecisions => {
                    members.push(("type".to_owned(), Out::Str("noul")));
                    members.push(("noul".to_owned(), Out::Number(noul.raw.clone())));
                    if let Some(confidence) = confidence {
                        members
                            .push(("confidence".to_owned(), Out::Number(confidence.raw.clone())));
                    }
                }
                Protocol::GeminiDecisions => {
                    if !(0.01..=0.99).contains(&noul.value) {
                        return Err(CodecError::upstream_failed());
                    }
                    let expected_confidence = binary_confidence(noul)?;
                    let confidence = match confidence {
                        Some(confidence) => {
                            if !decimal_equal(&confidence.raw, &expected_confidence) {
                                return Err(CodecError::upstream_failed());
                            }
                            confidence.raw.clone()
                        }
                        None => expected_confidence,
                    };
                    members.push(("type".to_owned(), Out::Str("noul")));
                    members.push(("noul".to_owned(), Out::Number(noul.raw.clone())));
                    members.push(("confidence".to_owned(), Out::Number(confidence)));
                }
                Protocol::OpenAiDecisions => {
                    members.push(("type".to_owned(), Out::Str("predicate")));
                    members.push(("name".to_owned(), Out::OwnedStr(question.name.clone())));
                    members.push(("probability".to_owned(), Out::Number(noul.raw.clone())));
                }
            }
            Ok(Out::Object(members))
        }
        AnswerValue::Choice {
            choice,
            confidence,
            probabilities,
        } => {
            let mut members = Vec::new();
            match client {
                Protocol::SystemOne => {
                    let choice = text_choice(choice)?;
                    let probabilities = probabilities
                        .as_ref()
                        .ok_or_else(CodecError::upstream_failed)?;
                    let confidence = confidence
                        .as_ref()
                        .ok_or_else(CodecError::upstream_failed)?;
                    members.push(("type".to_owned(), Out::Str("choice")));
                    members.push(("choice".to_owned(), Out::OwnedStr(choice.to_owned())));
                    members.push(("confidence".to_owned(), Out::Number(confidence.raw.clone())));
                    members.push(("probabilities".to_owned(), choice_map(probabilities)));
                }
                Protocol::OpenRouterDecisions => {
                    let choice = text_choice(choice)?;
                    members.push(("type".to_owned(), Out::Str("choice")));
                    members.push(("choice".to_owned(), Out::OwnedStr(choice.to_owned())));
                    if let Some(confidence) = confidence {
                        members
                            .push(("confidence".to_owned(), Out::Number(confidence.raw.clone())));
                    }
                    if let Some(probabilities) = probabilities {
                        members.push(("probabilities".to_owned(), choice_map(probabilities)));
                    }
                }
                Protocol::GeminiDecisions => {
                    let choice = text_choice(choice)?;
                    let probabilities = probabilities
                        .as_ref()
                        .ok_or_else(CodecError::upstream_failed)?;
                    let (top_value, top_raw) = top_choice(probabilities)?;
                    let chosen = probabilities
                        .iter()
                        .find(|(value, _)| value == &ChoiceValue::Text(choice.to_owned()))
                        .ok_or_else(CodecError::upstream_failed)?;
                    if !close(chosen.1.value, top_value) {
                        return Err(CodecError::upstream_failed());
                    }
                    let confidence = match confidence {
                        Some(confidence) => {
                            if !close(confidence.value, top_value) {
                                return Err(CodecError::upstream_failed());
                            }
                            confidence.raw.clone()
                        }
                        None => top_raw,
                    };
                    members.push(("type".to_owned(), Out::Str("choice")));
                    members.push(("choice".to_owned(), Out::OwnedStr(choice.to_owned())));
                    members.push(("confidence".to_owned(), Out::Number(confidence)));
                    members.push(("probabilities".to_owned(), choice_map(probabilities)));
                }
                Protocol::OpenAiDecisions => {
                    let probabilities = probabilities
                        .as_ref()
                        .ok_or_else(CodecError::upstream_failed)?;
                    let confidence = confidence
                        .as_ref()
                        .ok_or_else(CodecError::upstream_failed)?;
                    members.push(("type".to_owned(), Out::Str("choice")));
                    members.push(("name".to_owned(), Out::OwnedStr(question.name.clone())));
                    members.push(("choice".to_owned(), choice_out(choice)));
                    members.push(("confidence".to_owned(), Out::Number(confidence.raw.clone())));
                    let mut options = Vec::with_capacity(probabilities.len());
                    for (value, probability) in probabilities {
                        options.push(Out::Object(vec![
                            ("value".to_owned(), choice_out(value)),
                            (
                                "probability".to_owned(),
                                Out::Number(probability.raw.clone()),
                            ),
                        ]));
                    }
                    members.push(("probabilities".to_owned(), Out::Array(options)));
                }
            }
            Ok(Out::Object(members))
        }
        AnswerValue::Score {
            score,
            confidence,
            probabilities,
            legend,
        } => {
            let mut members = Vec::new();
            match client {
                Protocol::SystemOne => {
                    let probabilities = probabilities
                        .as_ref()
                        .ok_or_else(CodecError::upstream_failed)?;
                    let legend = score_legend(legend, probabilities)?;
                    let confidence = confidence
                        .as_ref()
                        .ok_or_else(CodecError::upstream_failed)?;
                    members.push(("type".to_owned(), Out::Str("score")));
                    members.push(("score".to_owned(), Out::Number(score.raw.clone())));
                    members.push(("confidence".to_owned(), Out::Number(confidence.raw.clone())));
                    members.push(("legend".to_owned(), legend_out(&legend)));
                    members.push(("probabilities".to_owned(), score_map(probabilities)));
                }
                Protocol::OpenRouterDecisions => {
                    members.push(("type".to_owned(), Out::Str("score")));
                    members.push(("score".to_owned(), Out::Number(score.raw.clone())));
                    if let Some(confidence) = confidence {
                        members
                            .push(("confidence".to_owned(), Out::Number(confidence.raw.clone())));
                    }
                    if let Some(probabilities) = probabilities {
                        members.push(("probabilities".to_owned(), score_map(probabilities)));
                        let legend = if let Some(legend) = legend {
                            Some(legend.clone())
                        } else if probabilities.iter().all(|entry| entry.label.is_some()) {
                            Some(score_legend(&None, probabilities)?)
                        } else {
                            None
                        };
                        if let Some(legend) = legend {
                            members.push(("legend".to_owned(), legend_out(&legend)));
                        }
                    }
                }
                Protocol::GeminiDecisions => {
                    let probabilities = probabilities
                        .as_ref()
                        .ok_or_else(CodecError::upstream_failed)?;
                    let legend = score_legend(legend, probabilities)?;
                    let (top_value, top_raw) = top_score(probabilities)?;
                    let confidence = match confidence {
                        Some(confidence) => {
                            if !close(confidence.value, top_value) {
                                return Err(CodecError::upstream_failed());
                            }
                            confidence.raw.clone()
                        }
                        None => top_raw,
                    };
                    members.push(("type".to_owned(), Out::Str("score")));
                    members.push(("score".to_owned(), Out::Number(score.raw.clone())));
                    members.push(("confidence".to_owned(), Out::Number(confidence)));
                    members.push(("legend".to_owned(), legend_out(&legend)));
                    members.push(("probabilities".to_owned(), score_map(probabilities)));
                }
                Protocol::OpenAiDecisions => {
                    let probabilities = probabilities
                        .as_ref()
                        .ok_or_else(CodecError::upstream_failed)?;
                    let confidence = confidence
                        .as_ref()
                        .ok_or_else(CodecError::upstream_failed)?;
                    members.push(("type".to_owned(), Out::Str("score")));
                    members.push(("name".to_owned(), Out::OwnedStr(question.name.clone())));
                    members.push(("score".to_owned(), Out::Number(score.raw.clone())));
                    members.push(("confidence".to_owned(), Out::Number(confidence.raw.clone())));
                    let mut items = Vec::with_capacity(probabilities.len());
                    // The other wires key a distribution by level index only.
                    // The labels are the ones this client sent.
                    for (entry, label) in probabilities.iter().zip(&question.score) {
                        let label = label.as_ref().ok_or_else(CodecError::upstream_failed)?;
                        items.push(Out::Object(vec![
                            ("value".to_owned(), Out::Number(entry.index.to_string())),
                            ("label".to_owned(), Out::OwnedStr(label.clone())),
                            (
                                "probability".to_owned(),
                                Out::Number(entry.probability.raw.clone()),
                            ),
                        ]));
                    }
                    members.push(("probabilities".to_owned(), Out::Array(items)));
                }
            }
            Ok(Out::Object(members))
        }
        // Different wires never get this far with an unknown type.
        AnswerValue::Unread => Err(CodecError::upstream_failed()),
        AnswerValue::Box { edges, confidence } => {
            if !target.capabilities.boxes
                || !matches!(client, Protocol::SystemOne | Protocol::OpenRouterDecisions)
            {
                return Err(CodecError::upstream_failed());
            }
            let mut members = vec![
                ("type".to_owned(), Out::Str("box")),
                (
                    "box".to_owned(),
                    Out::Object(vec![
                        ("top".to_owned(), Out::Number(edges.top.raw.clone())),
                        ("bottom".to_owned(), Out::Number(edges.bottom.raw.clone())),
                        ("left".to_owned(), Out::Number(edges.left.raw.clone())),
                        ("right".to_owned(), Out::Number(edges.right.raw.clone())),
                    ]),
                ),
            ];
            if client == Protocol::SystemOne {
                let confidence = match confidence {
                    Some(Some(value)) => Out::Number(value.raw.clone()),
                    Some(None) | None => Out::Null,
                };
                members.push(("confidence".to_owned(), confidence));
            } else if let Some(Some(value)) = confidence {
                members.push(("confidence".to_owned(), Out::Number(value.raw.clone())));
            }
            Ok(Out::Object(members))
        }
    }
}

fn text_choice(value: &ChoiceValue) -> Result<&str, CodecError> {
    match value {
        ChoiceValue::Text(text) => Ok(text),
        ChoiceValue::Bool(_) => Err(CodecError::upstream_failed()),
    }
}

fn choice_out(value: &ChoiceValue) -> Out<'static> {
    match value {
        ChoiceValue::Text(text) => Out::OwnedStr(text.clone()),
        ChoiceValue::Bool(boolean) => Out::Bool(*boolean),
    }
}

fn top_choice(probabilities: &[(ChoiceValue, Number)]) -> Result<(f64, String), CodecError> {
    let (value, number) = probabilities
        .iter()
        .max_by(|a, b| {
            a.1.value
                .partial_cmp(&b.1.value)
                .unwrap_or(std::cmp::Ordering::Equal)
        })
        .ok_or_else(CodecError::upstream_failed)?;
    let _ = value;
    Ok((number.value, number.raw.clone()))
}

fn top_score(probabilities: &[ScoreProbability]) -> Result<(f64, String), CodecError> {
    let number = probabilities
        .iter()
        .map(|entry| &entry.probability)
        .max_by(|a, b| {
            a.value
                .partial_cmp(&b.value)
                .unwrap_or(std::cmp::Ordering::Equal)
        })
        .ok_or_else(CodecError::upstream_failed)?;
    Ok((number.value, number.raw.clone()))
}

fn close(a: f64, b: f64) -> bool {
    (a - b).abs() <= 1e-12
}

/// The documented Gemini binary identity is exact decimal arithmetic. Keep the
/// generated confidence away from binary floating-point drift and refuse an
/// expansion that is not proportional to a real probability.
const MAX_DECIMAL_SCALE: usize = 4096;

#[derive(Debug, Clone, PartialEq, Eq)]
struct Decimal {
    /// Canonical non-zero digits with no leading or trailing zeroes.
    digits: String,
    /// value = digits * 10^exponent
    exponent: i64,
}

fn parse_decimal(raw: &str) -> Option<Decimal> {
    let mut text = raw;
    let negative = text.starts_with('-');
    if negative {
        text = &text[1..];
    }
    let (mantissa, exponent_part) = match text.find(['e', 'E']) {
        Some(index) => (&text[..index], Some(&text[index + 1..])),
        None => (text, None),
    };
    let exponent = match exponent_part {
        Some(value) => value.parse::<i64>().ok()?,
        None => 0,
    };
    let (integer, fraction) = match mantissa.find('.') {
        Some(index) => (&mantissa[..index], &mantissa[index + 1..]),
        None => (mantissa, ""),
    };
    if integer.is_empty() && fraction.is_empty() {
        return None;
    }
    let mut digits = String::with_capacity(integer.len() + fraction.len());
    digits.push_str(integer);
    digits.push_str(fraction);
    if !digits.bytes().all(|byte| byte.is_ascii_digit()) {
        return None;
    }
    let mut exponent = exponent.checked_sub(fraction.len() as i64)?;
    let first = digits.find(|ch| ch != '0');
    let mut digits = match first {
        Some(index) => digits[index..].to_owned(),
        None => {
            return Some(Decimal {
                digits: "0".to_owned(),
                exponent: 0,
            })
        }
    };
    while digits.ends_with('0') {
        digits.pop();
        exponent = exponent.checked_add(1)?;
    }
    if negative {
        return None;
    }
    Some(Decimal { digits, exponent })
}

fn decimal_equal(left: &str, right: &str) -> bool {
    match (parse_decimal(left), parse_decimal(right)) {
        (Some(left), Some(right)) => left == right,
        _ => false,
    }
}

fn decimal_less_than_half(value: &Decimal) -> Option<bool> {
    if value.exponent >= 0 {
        return Some(value.digits == "0");
    }
    let shift = usize::try_from(value.exponent.checked_neg()?).ok()?;
    if shift > MAX_DECIMAL_SCALE {
        return None;
    }
    let length = value.digits.len();
    if length < shift {
        return Some(true);
    }
    if length > shift {
        return Some(false);
    }
    let threshold = format!("5{}", "0".repeat(shift - 1));
    Some(value.digits.as_str() < threshold.as_str())
}

fn decimal_complement_one(value: &Decimal) -> Option<String> {
    if value.digits == "0" {
        return Some("1".to_owned());
    }
    if value.exponent >= 0 {
        return (value.digits == "1" && value.exponent == 0).then(|| "0".to_owned());
    }
    let scale = usize::try_from(value.exponent.checked_neg()?).ok()?;
    if scale > MAX_DECIMAL_SCALE || value.digits.len() > scale {
        return None;
    }
    let difference = subtract_from_power_of_ten(&value.digits, scale)?;
    let mut fraction = String::with_capacity(scale);
    fraction.push_str(&"0".repeat(scale - difference.len()));
    fraction.push_str(&difference);
    while fraction.ends_with('0') {
        fraction.pop();
    }
    if fraction.is_empty() {
        return None;
    }
    Some(format!("0.{fraction}"))
}

fn subtract_from_power_of_ten(digits: &str, scale: usize) -> Option<String> {
    if digits.len() > scale {
        return None;
    }
    let mut result = vec![b'0'; scale + 1];
    result[0] = b'1';
    let subtract = digits.as_bytes();
    let mut borrow = 0i16;
    for offset in 0..=scale {
        let index = scale - offset;
        let minuend = i16::from(result[index] - b'0') - borrow;
        let subtrahend = if offset < subtract.len() {
            i16::from(subtract[subtract.len() - 1 - offset] - b'0')
        } else {
            0
        };
        let mut value = minuend - subtrahend;
        if value < 0 {
            value += 10;
            borrow = 1;
        } else {
            borrow = 0;
        }
        result[index] = value as u8 + b'0';
    }
    if borrow != 0 {
        return None;
    }
    let result = String::from_utf8(result).ok()?;
    let trimmed = result.trim_start_matches('0');
    if trimmed.is_empty() {
        Some("0".to_owned())
    } else {
        Some(trimmed.to_owned())
    }
}

/// `max(noul, 1 - noul)` as an exact decimal string.
fn binary_confidence(noul: &Number) -> Result<String, CodecError> {
    let value = parse_decimal(&noul.raw).ok_or_else(CodecError::upstream_failed)?;
    if decimal_less_than_half(&value).ok_or_else(CodecError::upstream_failed)? {
        decimal_complement_one(&value).ok_or_else(CodecError::upstream_failed)
    } else {
        Ok(noul.raw.clone())
    }
}

/// A wire with only a probability has no slot for an independent confidence.
/// The documented Gemini-style redundant value may be omitted; anything else
/// must fail instead of being silently discarded.
fn reject_non_redundant_confidence(
    noul: &Number,
    confidence: &Option<Number>,
) -> Result<(), CodecError> {
    let Some(confidence) = confidence else {
        return Ok(());
    };
    let expected = binary_confidence(noul)?;
    if decimal_equal(&confidence.raw, &expected) {
        Ok(())
    } else {
        Err(CodecError::upstream_failed())
    }
}

fn choice_map(probabilities: &[(ChoiceValue, Number)]) -> Out<'static> {
    Out::Object(
        probabilities
            .iter()
            .map(|(value, probability)| {
                (
                    match value {
                        ChoiceValue::Text(text) => text.clone(),
                        ChoiceValue::Bool(true) => "true".to_owned(),
                        ChoiceValue::Bool(false) => "false".to_owned(),
                    },
                    Out::Number(probability.raw.clone()),
                )
            })
            .collect(),
    )
}

fn score_map(probabilities: &[ScoreProbability]) -> Out<'static> {
    Out::Object(
        probabilities
            .iter()
            .map(|entry| {
                (
                    entry.index.to_string(),
                    Out::Number(entry.probability.raw.clone()),
                )
            })
            .collect(),
    )
}

fn score_legend(
    legend: &Option<Vec<(u64, String)>>,
    probabilities: &[ScoreProbability],
) -> Result<Vec<(u64, String)>, CodecError> {
    if let Some(legend) = legend {
        return Ok(legend.clone());
    }
    probabilities
        .iter()
        .map(|entry| {
            entry
                .label
                .as_ref()
                .map(|label| (entry.index, label.clone()))
                .ok_or_else(CodecError::upstream_failed)
        })
        .collect()
}

fn legend_out(legend: &[(u64, String)]) -> Out<'static> {
    Out::Object(
        legend
            .iter()
            .map(|(index, label)| (index.to_string(), Out::OwnedStr(label.clone())))
            .collect(),
    )
}

fn parse_usage(doc: &JsonDoc<'_>, protocol: Protocol, usage: &Node) -> Result<Usage, CodecError> {
    let usage = usage.as_object().ok_or_else(|| {
        CodecError::upstream_failed().explain("upstream field \"usage\" must be a JSON object")
    })?;
    let get = |key: &str| {
        usage
            .iter()
            .find_map(|(name, value)| (name == key).then_some(value))
    };
    let counter = |value: Option<&Node>| -> Result<Option<u64>, CodecError> {
        match value {
            None => Ok(None),
            Some(value) => {
                if !value.is_number() {
                    return Err(CodecError::upstream_failed());
                }
                let text = number_text(doc.raw(value));
                if text.contains(['.', 'e', 'E']) {
                    return Ok(None);
                }
                text.parse::<u64>()
                    .map(Some)
                    .map_err(|_| CodecError::upstream_failed())
            }
        }
    };
    let mut parsed = match protocol {
        Protocol::SystemOne => Usage {
            input_tokens: counter(get("input_tokens"))?,
            output_tokens: counter(get("output_tokens"))?,
            ..Usage::default()
        },
        Protocol::OpenAiDecisions => Usage {
            input_tokens: counter(get("input_tokens"))?,
            output_tokens: counter(get("output_tokens"))?,
            total_tokens: counter(get("total_tokens"))?,
            cached_tokens: counter(get("input_tokens_details").and_then(|value| {
                value
                    .as_object()?
                    .iter()
                    .find_map(|(name, value)| (name == "cached_tokens").then_some(value))
            }))?,
            cache_write_tokens: counter(get("input_tokens_details").and_then(|value| {
                value
                    .as_object()?
                    .iter()
                    .find_map(|(name, value)| (name == "cache_write_tokens").then_some(value))
            }))?,
            reasoning_tokens: counter(get("output_tokens_details").and_then(|value| {
                value
                    .as_object()?
                    .iter()
                    .find_map(|(name, value)| (name == "reasoning_tokens").then_some(value))
            }))?,
            ..Usage::default()
        },
        Protocol::GeminiDecisions => Usage {
            input_tokens: counter(get("total_input_tokens"))?,
            output_tokens: counter(get("total_output_tokens"))?,
            total_tokens: counter(get("total_tokens"))?,
            cached_tokens: counter(get("total_cached_tokens"))?,
            ..Usage::default()
        },
        Protocol::OpenRouterDecisions => Usage {
            input_tokens: counter(get("input_tokens"))?,
            output_tokens: counter(get("output_tokens"))?,
            cached_tokens: counter(get("input_tokens_details").and_then(|value| {
                value
                    .as_object()?
                    .iter()
                    .find_map(|(name, value)| (name == "cached_tokens").then_some(value))
            }))?,
            cost: get("cost")
                .filter(|value| value.is_number())
                .map(|value| number_text(doc.raw(value))),
            ..Usage::default()
        },
    };
    if let Some(cost) = get("cost") {
        if protocol == Protocol::OpenRouterDecisions && !cost.is_number() {
            return Err(CodecError::upstream_failed());
        }
    }
    if parsed.is_empty() {
        parsed = Usage::default();
    }
    Ok(parsed)
}

fn optional_usage(usage: &Usage) -> Option<Usage> {
    if usage.is_empty() {
        None
    } else {
        Some(usage.clone())
    }
}

fn missing_usage(client: Protocol, field: &'static str) -> CodecError {
    CodecError::upstream_failed().explain(format!(
        "upstream response is missing required usage field \"{field}\" for {}",
        client.id()
    ))
}

fn emit_usage(client: Protocol, usage: &Usage) -> Result<Option<Out<'static>>, CodecError> {
    match client {
        Protocol::SystemOne => {
            let mut members = Vec::new();
            if let Some(value) = usage.input_tokens {
                members.push(("input_tokens".to_owned(), Out::Number(value.to_string())));
            }
            if let Some(value) = usage.output_tokens {
                members.push(("output_tokens".to_owned(), Out::Number(value.to_string())));
            }
            if members.is_empty() {
                Ok(None)
            } else {
                Ok(Some(Out::Object(members)))
            }
        }
        Protocol::OpenRouterDecisions => {
            let mut members = Vec::new();
            if let Some(value) = usage.input_tokens {
                members.push(("input_tokens".to_owned(), Out::Number(value.to_string())));
            }
            if let Some(value) = usage.output_tokens {
                members.push(("output_tokens".to_owned(), Out::Number(value.to_string())));
            }
            if let Some(value) = usage.cached_tokens {
                members.push((
                    "input_tokens_details".to_owned(),
                    Out::Object(vec![(
                        "cached_tokens".to_owned(),
                        Out::Number(value.to_string()),
                    )]),
                ));
            }
            if members.is_empty() {
                Ok(None)
            } else {
                Ok(Some(Out::Object(members)))
            }
        }
        Protocol::GeminiDecisions => {
            let input = usage
                .input_tokens
                .ok_or_else(|| missing_usage(client, "total_input_tokens"))?;
            let output = usage
                .output_tokens
                .ok_or_else(|| missing_usage(client, "total_output_tokens"))?;
            if output != 0 {
                return Err(CodecError::upstream_failed().explain(
                    "upstream usage field \"total_output_tokens\" is nonzero, but the gemini-decisions response schema documents zero output tokens",
                ));
            }
            let mut members = vec![
                (
                    "total_input_tokens".to_owned(),
                    Out::Number(input.to_string()),
                ),
                (
                    "total_output_tokens".to_owned(),
                    Out::Number(output.to_string()),
                ),
            ];
            // Gemini's total is optional. A zero output count does not prove
            // that the total equals input: internal token counts may be unknown.
            if let Some(total) = usage.total_tokens {
                members.push(("total_tokens".to_owned(), Out::Number(total.to_string())));
            }
            Ok(Some(Out::Object(members)))
        }
        Protocol::OpenAiDecisions => {
            let input = usage
                .input_tokens
                .ok_or_else(|| missing_usage(client, "input_tokens"))?;
            let output = usage
                .output_tokens
                .ok_or_else(|| missing_usage(client, "output_tokens"))?;
            // OpenAI requires counters that the other wires do not report. The
            // client sees zero for those; `TranslatedResponse::usage` keeps
            // them absent, so nothing is settled on a number nobody measured.
            let total = match usage.total_tokens {
                Some(total) => total,
                None => input
                    .checked_add(output)
                    .ok_or_else(CodecError::upstream_failed)?,
            };
            let cached = usage.cached_tokens.unwrap_or(0);
            let cache_write = usage.cache_write_tokens.unwrap_or(0);
            let reasoning = usage.reasoning_tokens.unwrap_or(0);
            Ok(Some(Out::Object(vec![
                ("input_tokens".to_owned(), Out::Number(input.to_string())),
                (
                    "input_tokens_details".to_owned(),
                    Out::Object(vec![
                        ("cached_tokens".to_owned(), Out::Number(cached.to_string())),
                        (
                            "cache_write_tokens".to_owned(),
                            Out::Number(cache_write.to_string()),
                        ),
                    ]),
                ),
                ("output_tokens".to_owned(), Out::Number(output.to_string())),
                (
                    "output_tokens_details".to_owned(),
                    Out::Object(vec![(
                        "reasoning_tokens".to_owned(),
                        Out::Number(reasoning.to_string()),
                    )]),
                ),
                ("total_tokens".to_owned(), Out::Number(total.to_string())),
            ])))
        }
    }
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

    const OPENAI_USAGE: &str = r#""usage":{"input_tokens":42,"input_tokens_details":{"cached_tokens":0,"cache_write_tokens":0},"output_tokens":0,"output_tokens_details":{"reasoning_tokens":0},"total_tokens":42}"#;

    #[test]
    fn openai_answers_must_follow_the_sent_question_order() {
        let client = br#"{"model":"build","state":"evidence","questions":{"zulu":{"type":"noul","instructions":"z"},"alpha":{"type":"noul","instructions":"a"}}}"#;
        let reversed = br#"{"model":"gpt-6-luna","answers":[{"type":"predicate","name":"zulu","probability":0.8},{"type":"predicate","name":"alpha","probability":0.2}]}"#;
        let ordered = br#"{"model":"gpt-6-luna","answers":[{"type":"predicate","name":"alpha","probability":0.2},{"type":"predicate","name":"zulu","probability":0.8}]}"#;
        let route = target(
            Protocol::OpenAiDecisions,
            "gpt-6-luna",
            Capabilities::default(),
        );

        let err = translate_response(
            Protocol::OpenAiDecisions,
            reversed,
            Protocol::SystemOne,
            client,
            &route,
        )
        .unwrap_err();
        assert_eq!(err.status, 502);

        let translated = translate_response(
            Protocol::OpenAiDecisions,
            ordered,
            Protocol::SystemOne,
            client,
            &route,
        )
        .unwrap();
        let doc = JsonDoc::parse(&translated.body).unwrap();
        let answers = doc.root().get("answers").unwrap().as_object().unwrap();
        assert_eq!(
            answers
                .iter()
                .map(|(name, _)| name.as_str())
                .collect::<Vec<_>>(),
            vec!["alpha", "zulu"]
        );
    }

    #[test]
    fn score_labels_must_match_the_sent_rubric_indexes() {
        let client = br#"{"model":"build","state":"evidence","questions":{"severity":{"type":"score","instructions":"Rate it","criteria":["Low","High"]}}}"#;
        let swapped = br#"{"model":"gpt-6-luna","answers":[{"type":"score","name":"severity","score":0.0,"probabilities":[{"value":0,"label":"High","probability":0.9},{"value":1,"label":"Low","probability":0.1}],"confidence":0.9}]}"#;
        let ordered = br#"{"model":"gpt-6-luna","answers":[{"type":"score","name":"severity","score":0.0,"probabilities":[{"value":0,"label":"Low","probability":0.9},{"value":1,"label":"High","probability":0.1}],"confidence":0.9}]}"#;
        let route = target(
            Protocol::OpenAiDecisions,
            "gpt-6-luna",
            Capabilities::default(),
        );

        let err = translate_response(
            Protocol::OpenAiDecisions,
            swapped,
            Protocol::SystemOne,
            client,
            &route,
        )
        .unwrap_err();
        assert_eq!(err.status, 502);
        assert!(translate_response(
            Protocol::OpenAiDecisions,
            ordered,
            Protocol::SystemOne,
            client,
            &route,
        )
        .is_ok());

        let map_swapped = br#"{"model":"router-model","answers":{"severity":{"type":"score","score":0.0,"confidence":0.9,"legend":{"0":"High","1":"Low"},"probabilities":{"0":0.9,"1":0.1}}}}"#;
        let map_route = target(
            Protocol::OpenRouterDecisions,
            "router-model",
            Capabilities::default(),
        );
        let err = translate_response(
            Protocol::OpenRouterDecisions,
            map_swapped,
            Protocol::SystemOne,
            client,
            &map_route,
        )
        .unwrap_err();
        assert_eq!(err.status, 502);
    }

    #[test]
    fn non_redundant_binary_confidence_is_not_dropped() {
        let client = br#"{"model":"build","state":"evidence","questions":{"check":{"type":"noul","instructions":"Check it"}}}"#;
        let route = target(
            Protocol::OpenRouterDecisions,
            "router-model",
            Capabilities::default(),
        );
        let independent = br#"{"model":"router-model","answers":{"check":{"type":"noul","noul":0.75,"confidence":0.4}}}"#;
        let err = translate_response(
            Protocol::OpenRouterDecisions,
            independent,
            Protocol::SystemOne,
            client,
            &route,
        )
        .unwrap_err();
        assert_eq!(err.status, 502);

        let redundant = br#"{"model":"router-model","answers":{"check":{"type":"noul","noul":0.75,"confidence":0.75}}}"#;
        let translated = translate_response(
            Protocol::OpenRouterDecisions,
            redundant,
            Protocol::SystemOne,
            client,
            &route,
        )
        .unwrap();
        let doc = JsonDoc::parse(&translated.body).unwrap();
        let answer = doc.root().get("answers").unwrap().get("check").unwrap();
        assert!(answer.get("confidence").is_none());
    }

    #[test]
    fn binary_confidence_fails_closed_when_decimal_scale_is_unsupported() {
        let client =
            br#"{"model":"build","state":"evidence","questions":{"check":{"type":"noul"}}}"#;
        let route = TargetRoute::new(Protocol::OpenRouterDecisions, "wire-model");
        for tiny in ["1e-9223372036854775808", "1e-4097"] {
            let upstream = format!(
                r#"{{"model":"wire-model","answers":{{"check":{{"type":"noul","noul":{tiny},"confidence":{tiny}}}}}}}"#
            );
            assert_eq!(
                translate_response(
                    Protocol::OpenRouterDecisions,
                    upstream.as_bytes(),
                    Protocol::SystemOne,
                    client,
                    &route,
                )
                .unwrap_err(),
                CodecError::upstream_failed(),
                "decimal scale in {tiny}"
            );
        }
    }

    #[test]
    fn openai_binary_probability_becomes_exact_gemini_confidence() {
        let client = br#"{"model":"build","input":"evidence","questions":{"check":{"type":"noul","instructions":"Check it"}}}"#;
        let upstream = format!(
            r#"{{"model":"gpt-6-luna","answers":[{{"type":"predicate","name":"check","probability":0.18}}],{OPENAI_USAGE}}}"#
        );
        let route = target(
            Protocol::OpenAiDecisions,
            "gpt-6-luna",
            Capabilities::default(),
        );
        let translated = translate_response(
            Protocol::OpenAiDecisions,
            upstream.as_bytes(),
            Protocol::GeminiDecisions,
            client,
            &route,
        )
        .unwrap();
        let doc = JsonDoc::parse(&translated.body).unwrap();
        let answer = doc.root().get("answers").unwrap().get("check").unwrap();
        assert_eq!(
            std::str::from_utf8(doc.raw(answer.get("noul").unwrap())).unwrap(),
            "0.18"
        );
        assert_eq!(
            std::str::from_utf8(doc.raw(answer.get("confidence").unwrap())).unwrap(),
            "0.82"
        );
    }

    #[test]
    fn model_less_gemini_requires_an_explicit_serving_pin() {
        let client = br#"{"model":"build","state":"evidence","questions":{"check":{"type":"noul","instructions":"Check it"}}}"#;
        let upstream = br#"{"answers":{"check":{"type":"noul","noul":0.97,"confidence":0.97}},"usage":{"total_input_tokens":152,"total_output_tokens":0,"total_tokens":152}}"#;
        let unpinned = target(
            Protocol::GeminiDecisions,
            "gemini-decision-1",
            Capabilities::default(),
        );
        let err = translate_response(
            Protocol::GeminiDecisions,
            upstream,
            Protocol::SystemOne,
            client,
            &unpinned,
        )
        .unwrap_err();
        assert_eq!(err.status, 502);

        let pinned = target(
            Protocol::GeminiDecisions,
            "gemini-decision-1",
            Capabilities {
                exact_model: true,
                ..Capabilities::default()
            },
        );
        for invalid_pin in [
            target(
                Protocol::OpenRouterDecisions,
                "router-model",
                pinned.capabilities,
            ),
            target(Protocol::GeminiDecisions, "", pinned.capabilities),
        ] {
            assert_eq!(
                translate_response(
                    Protocol::GeminiDecisions,
                    upstream,
                    Protocol::SystemOne,
                    client,
                    &invalid_pin,
                )
                .unwrap_err(),
                CodecError::upstream_failed()
            );
        }
        let translated = translate_response(
            Protocol::GeminiDecisions,
            upstream,
            Protocol::SystemOne,
            client,
            &pinned,
        )
        .unwrap();
        let doc = JsonDoc::parse(&translated.body).unwrap();
        assert_eq!(
            doc.root().get("model").and_then(Node::as_str),
            Some("gemini-decision-1")
        );
    }

    #[test]
    fn model_less_openrouter_cannot_use_a_serving_pin() {
        let client =
            br#"{"model":"build","state":"evidence","questions":{"check":{"type":"noul"}}}"#;
        let upstream = br#"{"answers":{"check":{"type":"noul","noul":0.75}}}"#;
        for protocol in [Protocol::OpenRouterDecisions, Protocol::GeminiDecisions] {
            let pinned = TargetRoute::new(protocol, "wire-model").with_capabilities(Capabilities {
                exact_model: true,
                ..Capabilities::default()
            });
            assert_eq!(
                translate_response(
                    Protocol::OpenRouterDecisions,
                    upstream,
                    Protocol::SystemOne,
                    client,
                    &pinned,
                )
                .unwrap_err(),
                CodecError::upstream_failed()
            );
        }
    }

    #[test]
    fn index_must_be_canonical() {
        assert_eq!(parse_index("0").unwrap(), 0);
        assert!(parse_index("00").is_err());
        assert!(parse_index("-1").is_err());
    }

    #[test]
    fn a_transient_usage_omission_names_the_missing_field() {
        let client = br#"{"model":"build","input":"evidence","questions":[{"type":"predicate","name":"check","instructions":"Check it"}]}"#;
        let upstream =
            br#"{"model":"jev-latest","answers":{"check":{"type":"noul","noul":0.5}},"usage":{"input_tokens":2}}"#;
        let error = translate_response(
            Protocol::SystemOne,
            upstream,
            Protocol::OpenAiDecisions,
            client,
            &TargetRoute::new(Protocol::SystemOne, "jev-latest"),
        )
        .unwrap_err();
        assert_eq!(error.status, 502);
        assert_eq!(error.code, ErrorCode::UpstreamFailed);
        assert_eq!(
            error.diagnostic.as_deref(),
            Some(
                "upstream response is missing required usage field \"output_tokens\" for openai-decisions"
            )
        );

        let gemini_client = br#"{"model":"build","input":"evidence","questions":{"check":{"type":"noul","instructions":"Check it"}}}"#;
        let upstream = br#"{"model":"jev-latest","answers":{"check":{"type":"noul","noul":0.5}},"usage":{"input_tokens":2}}"#;
        let error = translate_response(
            Protocol::SystemOne,
            upstream,
            Protocol::GeminiDecisions,
            gemini_client,
            &TargetRoute::new(Protocol::SystemOne, "jev-latest"),
        )
        .unwrap_err();
        assert_eq!(
            error.diagnostic.as_deref(),
            Some("upstream response is missing required usage field \"total_output_tokens\" for gemini-decisions")
        );
    }

    #[test]
    fn a_missing_or_unknown_answer_is_described_without_echoing_upstream_text() {
        let client = br#"{"model":"build","state":"evidence","questions":{"zulu":{"type":"noul"},"alpha":{"type":"noul"}}}"#;
        let missing = br#"{"model":"jev-latest","answers":{"zulu":{"type":"noul","noul":0.5}}}"#;
        let error = translate_response(
            Protocol::SystemOne,
            missing,
            Protocol::SystemOne,
            client,
            &TargetRoute::new(Protocol::SystemOne, "jev-latest"),
        )
        .unwrap_err();
        assert_eq!(
            error.diagnostic.as_deref(),
            Some("upstream returned 1 answers for 2 sent questions")
        );

        let unknown = br#"{"model":"jev-latest","answers":{"zulu":{"type":"noul","noul":0.5},"upstream-only":{"type":"noul","noul":0.5}}}"#;
        let error = translate_response(
            Protocol::SystemOne,
            unknown,
            Protocol::SystemOne,
            client,
            &TargetRoute::new(Protocol::SystemOne, "jev-latest"),
        )
        .unwrap_err();
        let diagnostic = error.diagnostic.unwrap_or_default();
        assert_eq!(
            diagnostic,
            "upstream answers contain a question name that was not asked"
        );
        assert!(!diagnostic.contains("upstream-only"));
    }
}
