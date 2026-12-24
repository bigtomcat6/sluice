//! Question types this crate does not know.
//!
//! Between equal wires the body is only forwarded, so a type added by the vendor
//! must work without an update here. Between different wires it must be refused
//! before sending, and the refusal must say which question is at fault.

use sluice_decision::{translate_request, translate_response, ErrorCode, Protocol, TargetRoute};

/// `(wire, request, reply)`, each with one known and one future question.
const WIRES: [(Protocol, &str, &str); 4] = [
    (
        Protocol::OpenRouterDecisions,
        r#"{"model":"wire-model","state":"t","questions":{"known":{"type":"noul","instructions":"?"},"new":{"type":"multi_choice","instructions":"?","criteria":{"a":"A","b":"B"},"limit":2}}}"#,
        r#"{"id":"gen-dec-1","model":"m","answers":{"known":{"type":"noul","noul":0.5},"new":{"type":"multi_choice","choices":["a","b"]}},"usage":{"input_tokens":3,"output_tokens":4}}"#,
    ),
    (
        Protocol::SystemOne,
        r#"{"model":"wire-model","state":"t","questions":{"known":{"type":"noul","instructions":"?"},"new":{"type":"rank","instructions":"?","items":["a","b"]}}}"#,
        r#"{"model":"m","answers":{"known":{"type":"noul","noul":0.5},"new":{"type":"rank","order":[1,0]}},"usage":{"input_tokens":3,"output_tokens":4}}"#,
    ),
    (
        Protocol::GeminiDecisions,
        r#"{"model":"wire-model","input":"t","questions":{"known":{"type":"noul","instructions":"?"},"new":{"type":"rank","items":["a","b"]}}}"#,
        r#"{"answers":{"known":{"type":"noul","noul":0.5,"confidence":0.5},"new":{"type":"rank","order":[1,0]}},"usage":{"total_input_tokens":3,"total_output_tokens":0}}"#,
    ),
    (
        Protocol::OpenAiDecisions,
        r#"{"model":"wire-model","input":"t","questions":[{"type":"predicate","name":"known","instructions":"?"},{"type":"rank","name":"new","items":["a","b"]}]}"#,
        r#"{"model":"m","answers":[{"type":"predicate","name":"known","probability":0.5},{"type":"rank","name":"new","order":[1,0]}],"usage":{"input_tokens":3,"output_tokens":4}}"#,
    ),
];

#[test]
fn an_unknown_type_is_forwarded_unchanged_between_equal_wires() {
    for (wire, request, reply) in WIRES {
        let target = TargetRoute::new(wire, "wire-model");
        let sent = translate_request(wire, request.as_bytes(), &target)
            .unwrap_or_else(|err| panic!("{wire:?} request: {err:?}"));
        assert_eq!(String::from_utf8(sent.body).unwrap(), request, "{wire:?}");
        let back = translate_response(wire, reply.as_bytes(), wire, request.as_bytes(), &target)
            .unwrap_or_else(|err| panic!("{wire:?} reply: {err:?}"));
        assert_eq!(String::from_utf8(back.body).unwrap(), reply, "{wire:?}");
        assert_eq!(back.usage.unwrap().input_tokens, Some(3), "{wire:?}");
    }
}

#[test]
fn openrouter_accepts_its_second_name_for_a_yes_or_no_question() {
    let request = r#"{"model":"wire-model","state":"t","questions":{"q":{"type":"predicate","instructions":"?"}}}"#;
    let target = TargetRoute::new(Protocol::OpenRouterDecisions, "wire-model");
    let wire = Protocol::OpenRouterDecisions;
    translate_request(wire, request.as_bytes(), &target).unwrap();
    for answer in [
        r#"{"type":"noul","noul":0.5}"#,
        r#"{"type":"predicate","predicate":0.5}"#,
    ] {
        let reply = format!(r#"{{"model":"m","answers":{{"q":{answer}}}}}"#);
        translate_response(wire, reply.as_bytes(), wire, request.as_bytes(), &target)
            .unwrap_or_else(|err| panic!("{answer}: {err:?}"));
    }
}

#[test]
fn an_unknown_type_is_refused_by_question_between_different_wires() {
    for (source, request, _) in WIRES {
        for (target, _, _) in WIRES {
            if source == target {
                continue;
            }
            let err = translate_request(
                source,
                request.as_bytes(),
                &TargetRoute::new(target, "wire-model"),
            )
            .unwrap_err();
            assert_eq!(
                (err.status, err.code),
                (400, ErrorCode::UnsupportedFeature),
                "{source:?}->{target:?}"
            );
            let message = err.diagnostic.unwrap();
            assert!(message.contains("question 2"), "{source:?}: {message}");
        }
    }
}

#[test]
fn known_questions_keep_their_checks_next_to_an_unknown_one() {
    let (wire, request, _) = WIRES[0];
    let target = TargetRoute::new(wire, "wire-model");
    for reply in [
        // The known question got another type of answer.
        r#"{"model":"m","answers":{"known":{"type":"multi_choice","choices":[]},"new":{"type":"multi_choice","choices":[]}}}"#,
        // The unknown question got no answer.
        r#"{"model":"m","answers":{"known":{"type":"noul","noul":0.5}}}"#,
        // An answer nobody asked for.
        r#"{"model":"m","answers":{"known":{"type":"noul","noul":0.5},"other":{"type":"multi_choice","choices":[]}}}"#,
    ] {
        let err = translate_response(wire, reply.as_bytes(), wire, request.as_bytes(), &target)
            .unwrap_err();
        assert_eq!(err.status, 502, "{reply}");
    }
    for question in [
        r#"{"type":"noul","instructions":"?","extra":1}"#,
        r#"{"type":"","instructions":"?"}"#,
        r#"{"type":7}"#,
        r#"{"instructions":"?"}"#,
        r#"{"type":"box","instructions":"?"}"#,
    ] {
        let body = format!(r#"{{"model":"m","state":"t","questions":{{"q":{question}}}}}"#);
        let err = translate_request(wire, body.as_bytes(), &target).unwrap_err();
        assert_eq!(err.status, 400, "{question}");
    }
}
