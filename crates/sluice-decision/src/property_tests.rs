//! Deterministic randomized correspondence and parser-robustness tests.

use crate::json::{JsonDoc, Node, Out, PARSE_COUNT};
use crate::model::{Capabilities, ErrorCode, Protocol, TargetRoute};
use crate::request::QuestionKind;
use crate::{translate_error, translate_request, translate_response};

#[derive(Clone)]
struct Rng(u64);

impl Rng {
    fn new(seed: u64) -> Self {
        Self(seed.wrapping_mul(0x9E37_79B9_7F4A_7C15) | 1)
    }

    fn next(&mut self) -> u64 {
        let mut value = self.0;
        value ^= value << 13;
        value ^= value >> 7;
        value ^= value << 17;
        self.0 = value;
        value
    }

    fn below(&mut self, upper: usize) -> usize {
        (self.next() as usize) % upper.max(1)
    }
}

#[derive(Clone)]
struct PortableQuestion {
    name: String,
    kind: QuestionKind,
    instructions: String,
    choices: Vec<(String, String)>,
    score: Vec<String>,
}

#[derive(Clone)]
struct Portable {
    text: String,
    questions: Vec<PortableQuestion>,
}

fn random_text(rng: &mut Rng, min: usize, max: usize) -> String {
    const ALPHABET: &[char] = &[
        'a', 'b', 'c', 'x', 'y', 'z', '0', '7', ' ', '\n', '\t', '"', '\\', 'é', '中', '😀',
    ];
    let length = min + rng.below(max - min + 1);
    let mut text = String::new();
    for _ in 0..length {
        text.push(ALPHABET[rng.below(ALPHABET.len())]);
    }
    text
}

fn random_name(rng: &mut Rng) -> String {
    const ALPHABET: &[char] = &[
        'a', 'b', 'c', 'd', 'e', 'f', 'g', 'h', 'i', 'j', 'k', 'l', 'm', 'n', 'o', 'p', 'q', 'r',
        's', 't', 'u', 'v', 'w', 'x', 'y', 'z', '0', '1', '2', '3', '4', '5', '6', '7', '8', '9',
        '_', '-',
    ];
    let length = 1 + rng.below(10);
    let mut name = String::new();
    for _ in 0..length {
        name.push(ALPHABET[rng.below(ALPHABET.len())]);
    }
    name
}

fn random_portable(rng: &mut Rng) -> Portable {
    let text = random_text(rng, 0, 60);
    let question_count = 1 + rng.below(5);
    let mut names = Vec::new();
    let mut questions = Vec::with_capacity(question_count);
    for _ in 0..question_count {
        let mut name = random_name(rng);
        while names.contains(&name) {
            name = random_name(rng);
        }
        names.push(name.clone());
        let kind = match rng.below(3) {
            0 => QuestionKind::Binary,
            1 => QuestionKind::Choice,
            _ => QuestionKind::Score,
        };
        let mut choices = Vec::new();
        if kind == QuestionKind::Choice {
            let count = 2 + rng.below(4);
            for index in 0..count {
                let value = format!("option_{index}_{}", random_name(rng));
                let description = random_text(rng, 1, 20);
                choices.push((value, description));
            }
        }
        let mut score = Vec::new();
        if kind == QuestionKind::Score {
            let count = 2 + rng.below(9);
            for _ in 0..count {
                score.push(random_text(rng, 1, 20));
            }
        }
        questions.push(PortableQuestion {
            name,
            kind,
            instructions: random_text(rng, 1, 40),
            choices,
            score,
        });
    }
    Portable { text, questions }
}

fn caps(protocol: Protocol) -> Capabilities {
    Capabilities {
        images: false,
        structured: matches!(
            protocol,
            Protocol::SystemOne | Protocol::OpenRouterDecisions
        ),
        boxes: false,
        exact_model: true,
    }
}

fn route(protocol: Protocol, model: &str) -> TargetRoute<'_> {
    TargetRoute {
        protocol,
        model,
        capabilities: caps(protocol),
    }
}

fn request_body(protocol: Protocol, request: &Portable) -> Vec<u8> {
    match protocol {
        Protocol::SystemOne | Protocol::OpenRouterDecisions => Out::Object(vec![
            ("model".to_owned(), Out::Str("build")),
            ("state".to_owned(), Out::OwnedStr(request.text.clone())),
            ("questions".to_owned(), map_questions(request)),
        ])
        .to_bytes(),
        Protocol::GeminiDecisions => Out::Object(vec![
            ("model".to_owned(), Out::Str("build")),
            ("input".to_owned(), Out::OwnedStr(request.text.clone())),
            ("questions".to_owned(), map_questions(request)),
        ])
        .to_bytes(),
        Protocol::OpenAiDecisions => Out::Object(vec![
            ("model".to_owned(), Out::Str("build")),
            ("input".to_owned(), Out::OwnedStr(request.text.clone())),
            ("questions".to_owned(), array_questions(request)),
        ])
        .to_bytes(),
    }
}

fn map_questions(request: &Portable) -> Out<'static> {
    Out::Object(
        request
            .questions
            .iter()
            .map(|question| (question.name.clone(), question_definition(question, false)))
            .collect(),
    )
}

fn array_questions(request: &Portable) -> Out<'static> {
    Out::Array(
        request
            .questions
            .iter()
            .map(|question| question_definition(question, true))
            .collect(),
    )
}

fn question_definition(question: &PortableQuestion, openai: bool) -> Out<'static> {
    let mut members = Vec::new();
    let kind = match question.kind {
        QuestionKind::Binary => {
            if openai {
                "predicate"
            } else {
                "noul"
            }
        }
        QuestionKind::Choice => "choice",
        QuestionKind::Score => "score",
        QuestionKind::Box => unreachable!(),
    };
    members.push(("type".to_owned(), Out::Str(kind)));
    if openai {
        members.push(("name".to_owned(), Out::OwnedStr(question.name.clone())));
    }
    members.push((
        "instructions".to_owned(),
        Out::OwnedStr(question.instructions.clone()),
    ));
    match question.kind {
        QuestionKind::Binary => {}
        QuestionKind::Choice => {
            if openai {
                members.push((
                    "choices".to_owned(),
                    Out::Array(
                        question
                            .choices
                            .iter()
                            .map(|(value, description)| {
                                Out::Object(vec![
                                    ("value".to_owned(), Out::OwnedStr(value.clone())),
                                    ("description".to_owned(), Out::OwnedStr(description.clone())),
                                ])
                            })
                            .collect(),
                    ),
                ));
            } else {
                members.push((
                    "criteria".to_owned(),
                    Out::Object(
                        question
                            .choices
                            .iter()
                            .map(|(value, description)| {
                                (value.clone(), Out::OwnedStr(description.clone()))
                            })
                            .collect(),
                    ),
                ));
            }
        }
        QuestionKind::Score => {
            if openai {
                members.push((
                    "levels".to_owned(),
                    Out::Array(
                        question
                            .score
                            .iter()
                            .map(|label| {
                                Out::Object(vec![(
                                    "label".to_owned(),
                                    Out::OwnedStr(label.clone()),
                                )])
                            })
                            .collect(),
                    ),
                ));
            } else {
                members.push((
                    "criteria".to_owned(),
                    Out::Array(
                        question
                            .score
                            .iter()
                            .map(|label| Out::OwnedStr(label.clone()))
                            .collect(),
                    ),
                ));
            }
        }
        QuestionKind::Box => unreachable!(),
    }
    Out::Object(members)
}

fn parse(body: &[u8]) -> JsonDoc<'_> {
    JsonDoc::parse(body).expect("translated JSON")
}

fn get<'a>(node: &'a Node, key: &str) -> &'a Node {
    node.get(key).unwrap_or_else(|| panic!("missing {key}"))
}

fn assert_translation(
    protocol: Protocol,
    body: &[u8],
    model: &str,
    request: &Portable,
    same_wire: bool,
) {
    let doc = parse(body);
    let root = doc.root();
    assert_eq!(get(root, "model").as_str(), Some(model));
    let evidence_key = match protocol {
        Protocol::SystemOne | Protocol::OpenRouterDecisions => "state",
        Protocol::OpenAiDecisions | Protocol::GeminiDecisions => "input",
    };
    assert_eq!(
        get(root, evidence_key).as_str(),
        Some(request.text.as_str())
    );
    let questions = get(root, "questions");
    match protocol {
        Protocol::OpenAiDecisions => {
            let items = questions.as_array().expect("questions array");
            assert_eq!(items.len(), request.questions.len());
            let mut names: Vec<&str> = Vec::new();
            for item in items {
                let name = get(item, "name").as_str().unwrap();
                names.push(name);
                assert_question(item, request, name);
            }
            if !same_wire {
                let mut sorted = names.clone();
                sorted.sort();
                assert_eq!(names, sorted, "OpenAI questions are byte-sorted by name");
            }
        }
        _ => {
            let members = questions.as_object().expect("questions map");
            assert_eq!(members.len(), request.questions.len());
            for (name, value) in members {
                assert_question(value, request, name);
            }
        }
    }
}

fn assert_question(node: &Node, request: &Portable, name: &str) {
    let expected = request
        .questions
        .iter()
        .find(|question| question.name == name)
        .unwrap_or_else(|| panic!("unknown question {name}"));
    assert_eq!(
        get(node, "instructions").as_str(),
        Some(expected.instructions.as_str())
    );
    match expected.kind {
        QuestionKind::Binary => {
            let kind = get(node, "type").as_str().unwrap();
            assert!(kind == "noul" || kind == "predicate");
        }
        QuestionKind::Choice => {
            if let Some(criteria) = node.get("criteria").and_then(Node::as_object) {
                assert_eq!(criteria.len(), expected.choices.len());
                for (value, description) in &expected.choices {
                    let actual = criteria
                        .iter()
                        .find_map(|(key, node)| (key == value).then_some(node))
                        .unwrap_or_else(|| panic!("missing choice {value}"));
                    assert_eq!(actual.as_str(), Some(description.as_str()));
                }
            } else {
                let choices = get(node, "choices").as_array().expect("choices");
                assert_eq!(choices.len(), expected.choices.len());
                let values: Vec<&str> = choices
                    .iter()
                    .map(|choice| get(choice, "value").as_str().unwrap())
                    .collect();
                for (value, description) in &expected.choices {
                    let choice = choices
                        .iter()
                        .find(|choice| get(choice, "value").as_str() == Some(value))
                        .unwrap_or_else(|| panic!("missing choice {value}"));
                    assert_eq!(
                        get(choice, "description").as_str(),
                        Some(description.as_str())
                    );
                }
                let mut sorted = values.clone();
                sorted.sort();
                assert_eq!(values, sorted, "map to array orders option IDs");
            }
        }
        QuestionKind::Score => {
            let actual: Vec<&str> = if let Some(criteria) = node.get("criteria") {
                criteria
                    .as_array()
                    .expect("score criteria")
                    .iter()
                    .map(|item| item.as_str().unwrap())
                    .collect()
            } else {
                get(node, "levels")
                    .as_array()
                    .unwrap()
                    .iter()
                    .map(|level| get(level, "label").as_str().unwrap())
                    .collect()
            };
            assert_eq!(actual, expected.score);
        }
        QuestionKind::Box => unreachable!(),
    }
}

#[test]
fn randomized_requests_round_trip_with_matching_questions() {
    let protocols = [
        Protocol::SystemOne,
        Protocol::OpenAiDecisions,
        Protocol::GeminiDecisions,
        Protocol::OpenRouterDecisions,
    ];
    for seed in 0..40u64 {
        let mut rng = Rng::new(seed + 1);
        let request = random_portable(&mut rng);
        for source in protocols {
            let body = request_body(source, &request);
            for target in protocols {
                let forward = match translate_request(source, &body, &route(target, "wire-model")) {
                    Ok(forward) => forward,
                    Err(err) => {
                        // OpenAI Decisions ingress must match OpenAI response
                        // usage accounting; every other wire schema lacks at
                        // least one required counter, so preflight rejects
                        // the pair before any send.
                        if source == Protocol::OpenAiDecisions
                            && target != Protocol::OpenAiDecisions
                        {
                            assert!(
                                err.code == ErrorCode::UnsupportedFeature,
                                "seed {seed} {source:?}->{target:?}: {err:?}"
                            );
                            assert!(
                                err.diagnostic.is_some(),
                                "seed {seed} {source:?}->{target:?}: {err:?}"
                            );
                            continue;
                        }
                        panic!("seed {seed} {source:?}->{target:?}: {err:?}")
                    }
                };
                assert_translation(
                    target,
                    &forward.body,
                    "wire-model",
                    &request,
                    source == target,
                );

                let back = match translate_request(
                    target,
                    &forward.body,
                    &route(source, "roundtrip-model"),
                ) {
                    Ok(back) => back,
                    Err(err)
                        if target == Protocol::OpenAiDecisions
                            && source != Protocol::OpenAiDecisions =>
                    {
                        assert!(
                            err.code == ErrorCode::UnsupportedFeature && err.diagnostic.is_some(),
                            "seed {seed} {target:?}->{source:?} back: {err:?}"
                        );
                        continue;
                    }
                    Err(err) => {
                        panic!("seed {seed} {target:?}->{source:?} back: {err:?}")
                    }
                };
                assert_translation(
                    source,
                    &back.body,
                    "roundtrip-model",
                    &request,
                    source == target,
                );
            }
        }
    }
}

#[test]
fn system_one_state_raw_bytes_survive_one_parse() {
    let state = br#"{ "a" : [1, 2,  {"b" : "x\\y"} ], "text":"caf\u00e9" }"#;
    let body = [
        br#"{"model":"build","state":"#.as_slice(),
        state,
        br#","questions":{"ok":{"type":"noul","instructions":"check"}}}"#.as_slice(),
    ]
    .concat();
    PARSE_COUNT.with(|count| count.set(0));
    let translated = translate_request(
        Protocol::SystemOne,
        &body,
        &route(Protocol::OpenRouterDecisions, "jev-latest"),
    )
    .expect("map to map");
    assert_eq!(
        PARSE_COUNT.with(|count| count.get()),
        1,
        "one full request parse, state is copied raw"
    );
    assert!(
        translated
            .body
            .windows(state.len())
            .any(|window| window == state),
        "System One state bytes were rewritten"
    );

    PARSE_COUNT.with(|count| count.set(0));
    let same = translate_request(
        Protocol::SystemOne,
        &body,
        &route(Protocol::SystemOne, "jev-latest"),
    )
    .expect("same wire");
    assert_eq!(PARSE_COUNT.with(|count| count.get()), 1);
    assert!(same.body.windows(state.len()).any(|window| window == state));
}

#[test]
fn parser_and_codecs_never_panic_on_random_input() {
    let mut rng = Rng::new(0xD3C1_5104);
    for iteration in 0..20_000 {
        let length = rng.below(257);
        let mut bytes = Vec::with_capacity(length);
        for _ in 0..length {
            bytes.push((rng.next() & 0xFF) as u8);
        }
        let _ = JsonDoc::parse(&bytes);
        let route = route(Protocol::OpenAiDecisions, "model");
        let _ = translate_request(Protocol::SystemOne, &bytes, &route);
        let _ = translate_response(
            Protocol::SystemOne,
            &bytes,
            Protocol::OpenRouterDecisions,
            b"{}",
            &route,
        );
        let _ = translate_error(Protocol::GeminiDecisions, Protocol::SystemOne, 400, &bytes);
        let _ = iteration;
    }

    for iteration in 0..5_000 {
        let length = rng.below(200);
        let mut text = String::new();
        for _ in 0..length {
            text.push(
                [
                    '{', '}', '[', ']', ':', ',', '"', '\\', '0', '1', '9', 'a', 'n', 'u', 'l',
                    't', 'r', '-', '+', 'e', 'E', ' ', '\n',
                ][rng.below(23)],
            );
        }
        let _ = JsonDoc::parse(text.as_bytes());
        let _ = iteration;
    }
}

fn binary_client_body(client: Protocol) -> Vec<u8> {
    match client {
        Protocol::OpenAiDecisions => Out::Object(vec![
            ("model".to_owned(), Out::Str("build")),
            ("input".to_owned(), Out::Str("evidence")),
            (
                "questions".to_owned(),
                Out::Array(vec![Out::Object(vec![
                    ("type".to_owned(), Out::Str("predicate")),
                    ("name".to_owned(), Out::Str("check")),
                    ("instructions".to_owned(), Out::Str("Check it")),
                ])]),
            ),
        ])
        .to_bytes(),
        Protocol::GeminiDecisions => Out::Object(vec![
            ("model".to_owned(), Out::Str("build")),
            ("input".to_owned(), Out::Str("evidence")),
            (
                "questions".to_owned(),
                Out::Object(vec![(
                    "check".to_owned(),
                    Out::Object(vec![
                        ("type".to_owned(), Out::Str("noul")),
                        ("instructions".to_owned(), Out::Str("Check it")),
                    ]),
                )]),
            ),
        ])
        .to_bytes(),
        Protocol::SystemOne | Protocol::OpenRouterDecisions => Out::Object(vec![
            ("model".to_owned(), Out::Str("build")),
            ("state".to_owned(), Out::Str("evidence")),
            (
                "questions".to_owned(),
                Out::Object(vec![(
                    "check".to_owned(),
                    Out::Object(vec![
                        ("type".to_owned(), Out::Str("noul")),
                        ("instructions".to_owned(), Out::Str("Check it")),
                    ]),
                )]),
            ),
        ])
        .to_bytes(),
    }
}

fn binary_upstream(upstream: Protocol, probability: &str) -> Vec<u8> {
    match upstream {
        Protocol::SystemOne => Out::Object(vec![
            ("model".to_owned(), Out::Str("system-model")),
            (
                "answers".to_owned(),
                Out::Object(vec![(
                    "check".to_owned(),
                    Out::Object(vec![
                        ("type".to_owned(), Out::Str("noul")),
                        ("noul".to_owned(), Out::Number(probability.to_owned())),
                    ]),
                )]),
            ),
            (
                "usage".to_owned(),
                Out::Object(vec![
                    ("input_tokens".to_owned(), Out::Number("120".to_owned())),
                    ("output_tokens".to_owned(), Out::Number("0".to_owned())),
                ]),
            ),
        ])
        .to_bytes(),
        Protocol::OpenAiDecisions => Out::Object(vec![
            ("model".to_owned(), Out::Str("openai-model")),
            (
                "answers".to_owned(),
                Out::Array(vec![Out::Object(vec![
                    ("type".to_owned(), Out::Str("predicate")),
                    ("name".to_owned(), Out::Str("check")),
                    (
                        "probability".to_owned(),
                        Out::Number(probability.to_owned()),
                    ),
                ])]),
            ),
            (
                "usage".to_owned(),
                Out::Object(vec![
                    ("input_tokens".to_owned(), Out::Number("120".to_owned())),
                    (
                        "input_tokens_details".to_owned(),
                        Out::Object(vec![
                            ("cached_tokens".to_owned(), Out::Number("0".to_owned())),
                            ("cache_write_tokens".to_owned(), Out::Number("0".to_owned())),
                        ]),
                    ),
                    ("output_tokens".to_owned(), Out::Number("0".to_owned())),
                    (
                        "output_tokens_details".to_owned(),
                        Out::Object(vec![(
                            "reasoning_tokens".to_owned(),
                            Out::Number("0".to_owned()),
                        )]),
                    ),
                    ("total_tokens".to_owned(), Out::Number("120".to_owned())),
                ]),
            ),
        ])
        .to_bytes(),
        Protocol::GeminiDecisions => {
            let basis_points: u32 = probability
                .strip_prefix("0.")
                .expect("two-decimal probability")
                .parse()
                .expect("basis points");
            let confidence = if basis_points >= 50 {
                basis_points
            } else {
                100 - basis_points
            };
            Out::Object(vec![
                (
                    "answers".to_owned(),
                    Out::Object(vec![(
                        "check".to_owned(),
                        Out::Object(vec![
                            ("type".to_owned(), Out::Str("noul")),
                            ("noul".to_owned(), Out::Number(probability.to_owned())),
                            (
                                "confidence".to_owned(),
                                Out::Number(format!("0.{confidence:02}")),
                            ),
                        ]),
                    )]),
                ),
                (
                    "usage".to_owned(),
                    Out::Object(vec![
                        (
                            "total_input_tokens".to_owned(),
                            Out::Number("120".to_owned()),
                        ),
                        (
                            "total_output_tokens".to_owned(),
                            Out::Number("0".to_owned()),
                        ),
                        ("total_tokens".to_owned(), Out::Number("120".to_owned())),
                    ]),
                ),
            ])
            .to_bytes()
        }
        Protocol::OpenRouterDecisions => Out::Object(vec![
            ("model".to_owned(), Out::Str("router-model")),
            (
                "answers".to_owned(),
                Out::Object(vec![(
                    "check".to_owned(),
                    Out::Object(vec![
                        ("type".to_owned(), Out::Str("noul")),
                        ("noul".to_owned(), Out::Number(probability.to_owned())),
                    ]),
                )]),
            ),
            (
                "usage".to_owned(),
                Out::Object(vec![
                    ("input_tokens".to_owned(), Out::Number("120".to_owned())),
                    ("output_tokens".to_owned(), Out::Number("0".to_owned())),
                ]),
            ),
        ])
        .to_bytes(),
    }
}

fn answer_noul(body: &[u8]) -> f64 {
    let doc = parse(body);
    let answers = get(doc.root(), "answers");
    let answer = if let Some(items) = answers.as_array() {
        items.first().unwrap()
    } else {
        answers
            .as_object()
            .unwrap()
            .iter()
            .find(|(name, _)| name == "check")
            .map(|(_, value)| value)
            .unwrap()
    };
    let number = answer
        .get("noul")
        .or_else(|| answer.get("probability"))
        .expect("binary value");
    std::str::from_utf8(doc.raw(number))
        .unwrap()
        .parse()
        .unwrap()
}

#[test]
fn randomized_binary_response_numbers_are_preserved() {
    let protocols = [
        Protocol::SystemOne,
        Protocol::OpenAiDecisions,
        Protocol::GeminiDecisions,
        Protocol::OpenRouterDecisions,
    ];
    for seed in 0..80u64 {
        let mut rng = Rng::new(seed + 0xB1A5);
        let basis_points = 1 + rng.below(99);
        let probability = format!("0.{basis_points:02}");
        let value: f64 = probability.parse().unwrap();
        for upstream in protocols {
            let body = binary_upstream(upstream, &probability);
            for client in protocols {
                let target = route(upstream, "pinned-model");
                let result = translate_response(
                    upstream,
                    &body,
                    client,
                    &binary_client_body(client),
                    &target,
                );
                let must_succeed =
                    client != Protocol::OpenAiDecisions || upstream == Protocol::OpenAiDecisions;
                match result {
                    Ok(translated) => {
                        assert!(
                            must_succeed,
                            "seed {seed} {upstream:?}->{client:?}: unexpected success"
                        );
                        let actual = answer_noul(&translated.body);
                        assert!(
                            (actual - value).abs() < 1e-12,
                            "seed {seed} {upstream:?}->{client:?}: {actual} != {value}"
                        );
                        if client == Protocol::GeminiDecisions {
                            let doc = parse(&translated.body);
                            assert_eq!(
                                get(doc.root(), "usage").contains("total_tokens"),
                                matches!(
                                    upstream,
                                    Protocol::GeminiDecisions | Protocol::OpenAiDecisions
                                ),
                                "Gemini total must be present only when reported by {upstream:?}"
                            );
                            let answer = get(get(doc.root(), "answers"), "check");
                            let confidence: f64 = get(answer, "confidence")
                                .as_str()
                                .unwrap_or("")
                                .parse()
                                .unwrap_or_else(|_| {
                                    std::str::from_utf8(doc.raw(get(answer, "confidence")))
                                        .unwrap()
                                        .parse()
                                        .unwrap()
                                });
                            assert!(
                                (confidence - value.max(1.0 - value)).abs() < 1e-12,
                                "seed {seed}: Gemini confidence identity"
                            );
                        }
                    }
                    Err(_) => assert!(
                        !must_succeed,
                        "seed {seed} {upstream:?}->{client:?}: unexpected failure"
                    ),
                }
            }
        }
    }
}

#[test]
fn nonzero_output_cannot_be_advertised_as_gemini() {
    let body = Out::Object(vec![
        ("model".to_owned(), Out::Str("system-model")),
        (
            "answers".to_owned(),
            Out::Object(vec![(
                "check".to_owned(),
                Out::Object(vec![
                    ("type".to_owned(), Out::Str("noul")),
                    ("noul".to_owned(), Out::Number("0.25".to_owned())),
                ]),
            )]),
        ),
        (
            "usage".to_owned(),
            Out::Object(vec![
                ("input_tokens".to_owned(), Out::Number("120".to_owned())),
                ("output_tokens".to_owned(), Out::Number("3".to_owned())),
            ]),
        ),
    ])
    .to_bytes();
    let err = translate_response(
        Protocol::SystemOne,
        &body,
        Protocol::GeminiDecisions,
        &binary_client_body(Protocol::GeminiDecisions),
        &route(Protocol::SystemOne, "system-model"),
    )
    .unwrap_err();
    assert_eq!(err.status, 502);
}
