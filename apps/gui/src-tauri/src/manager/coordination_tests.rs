use super::*;
use crate::manager::coordination::*;
use std::{collections::HashMap, fs, path::Path};

fn coordination_fixture(name: &str) -> serde_json::Value {
    let root = Path::new(env!("CARGO_MANIFEST_DIR"))
        .join("../../../testdata/core-lifecycle/wire/coordination");
    serde_json::from_slice(&fs::read(root.join(name)).unwrap()).unwrap()
}

fn wire_root() -> std::path::PathBuf {
    Path::new(env!("CARGO_MANIFEST_DIR")).join("../../../testdata/core-lifecycle/wire")
}

fn legacy_wire(name: &str) -> Vec<u8> {
    fs::read(wire_root().join(name)).unwrap()
}

fn raw_of(case: &serde_json::Value) -> Vec<u8> {
    if let Some(text) = case.get("raw_text").and_then(serde_json::Value::as_str) {
        return text.as_bytes().to_vec();
    }
    if let Some(hex) = case.get("raw_hex").and_then(serde_json::Value::as_str) {
        assert_eq!(hex.len() % 2, 0, "raw_hex has whole bytes");
        let mut raw = Vec::with_capacity(hex.len() / 2);
        let bytes = hex.as_bytes();
        for pair in bytes.chunks_exact(2) {
            let digit = |value: u8| match value {
                b'0'..=b'9' => Some(value - b'0'),
                b'a'..=b'f' => Some(value - b'a' + 10),
                b'A'..=b'F' => Some(value - b'A' + 10),
                _ => None,
            };
            raw.push(digit(pair[0]).unwrap() << 4 | digit(pair[1]).expect("hex digit"));
        }
        return raw;
    }
    serde_json::to_vec(case.get("raw").expect("case raw")).unwrap()
}

fn cases(fixture: &serde_json::Value, key: &str) -> Vec<serde_json::Value> {
    let values = if key.is_empty() {
        fixture.as_array().cloned().unwrap_or_default()
    } else {
        fixture[key].as_array().cloned().unwrap_or_default()
    };
    assert!(!values.is_empty(), "fixture group {key} is empty");
    values
}

fn operation_result_case(name: &str) -> OperationResult {
    let fixture = coordination_fixture("results.json");
    for case in cases(&fixture, "cases") {
        if case["name"].as_str() == Some(name) {
            return match decode_reply(&raw_of(&case)).unwrap().result.unwrap() {
                ReplyResult::OperationResult(result) => result,
                other => panic!("{name}: unexpected result {other:?}"),
            };
        }
    }
    panic!("missing result fixture {name}");
}

#[test]
fn manager_coord_wire_strict() {
    let fixture = coordination_fixture("requests.json");
    let mut requests = HashMap::new();
    for case in cases(&fixture, "cases") {
        let name = case["name"].as_str().unwrap().to_owned();
        let request =
            decode_request(&raw_of(&case)).unwrap_or_else(|error| panic!("{name}: {error}"));
        assert_eq!(
            decode_request(&request.to_bytes().unwrap()).unwrap(),
            request,
            "{name}: request marshal/unmarshal changed shape"
        );
        requests.insert(name, request);
    }

    let register = &requests["register_custom"];
    assert_eq!(register.method, Method::RegisterCustom);
    assert_eq!(
        register.expected_revision.as_ref().unwrap().as_str(),
        "9007199254740993"
    );
    match &register.payload {
        Payload::RegisterCustom(payload) => {
            assert_eq!(payload.snapshot_ref, register.id);
            assert_eq!(payload.settings_revision.as_str(), "9007199254740992");
            assert_eq!(payload.snapshot_sha256, "1".repeat(64));
        }
        other => panic!("not register custom: {other:?}"),
    }
    assert_eq!(
        requests["register_custom_same_id_changed"].id, register.id,
        "same-ID digest fixture changed ID"
    );

    let handoff = &requests["handoff_manager_v2"];
    assert_eq!(handoff.method, Method::HandoffManagerV2);
    match &handoff.payload {
        Payload::HandoffManagerV2(payload) => {
            assert_eq!(payload.candidate_id, "candidate-1");
            assert_eq!(payload.successor_build.version, "2.0.0");
            assert!(payload.successor_build.validate().is_ok());
            let constructed_handoff = Request::handoff_manager_v2(
                handoff.id.clone(),
                Revision::from_u64(7),
                payload.clone(),
            )
            .unwrap();
            assert_eq!(constructed_handoff.method, Method::HandoffManagerV2);
        }
        other => panic!("not handoff v2: {other:?}"),
    }

    let query = &requests["operation_result"];
    assert_eq!(query.method, Method::OperationResult);
    assert!(query.expected_revision.is_none(), "query is read-only");
    assert!(query.expected_core.is_none(), "query is read-only");
    match &query.payload {
        Payload::OperationResult(payload) => assert_eq!(payload.operation_id, register.id),
        other => panic!("not operation result: {other:?}"),
    }

    let constructed = Request::register_custom(
        query.id.clone(),
        Revision::from_u64(7),
        RegisterCustomPayload {
            snapshot_ref: query.id.clone(),
            snapshot_sha256: "3".repeat(64),
            settings_revision: Revision::from_u64(6),
        },
    )
    .unwrap();
    assert_eq!(constructed.method, Method::RegisterCustom);
    assert_eq!(
        Request::operation_result(query.id.clone(), register.id.clone()).method,
        Method::OperationResult
    );
    assert_eq!(
        Request::register_custom(
            query.id.clone(),
            Revision::from_u64(7),
            RegisterCustomPayload {
                snapshot_ref: register.id.clone(),
                snapshot_sha256: "3".repeat(64),
                settings_revision: Revision::from_u64(6),
            },
        ),
        Err(Code::InvalidRequest),
        "snapshot_ref must equal the request ID"
    );

    let results = coordination_fixture("results.json");
    for case in cases(&results, "cases") {
        let name = case["name"].as_str().unwrap_or("<unnamed>");
        let reply = decode_reply(&raw_of(&case)).unwrap_or_else(|error| panic!("{name}: {error}"));
        assert_eq!(
            decode_reply(&reply.to_bytes().unwrap()).unwrap(),
            reply,
            "{name}: result marshal/unmarshal changed shape"
        );
    }

    let invalid = coordination_fixture("invalid.json");
    for case in cases(&invalid, "requests") {
        let name = case["name"].as_str().unwrap_or("<unnamed>");
        assert_eq!(
            decode_request(&raw_of(&case)),
            Err(Code::InvalidRequest),
            "request/{name}"
        );
    }
    for case in cases(&invalid, "results") {
        let name = case["name"].as_str().unwrap_or("<unnamed>");
        assert_eq!(
            decode_reply(&raw_of(&case)),
            Err(Code::InvalidRequest),
            "result/{name}"
        );
    }
}

#[test]
fn manager_coord_wire_result_invariant() {
    let fixture = coordination_fixture("results.json");
    let mut results = HashMap::new();
    for case in cases(&fixture, "cases") {
        let name = case["name"].as_str().unwrap().to_owned();
        match decode_reply(&raw_of(&case)).unwrap().result.unwrap() {
            ReplyResult::OperationResult(result) => {
                results.insert(name, result);
            }
            ReplyResult::Hello(hello) => {
                assert_eq!(name, "hello_coordination_capabilities");
                for capability in [
                    CAPABILITY_MANAGER_OWNED_CUSTOM_V1,
                    CAPABILITY_MANAGER_HANDOFF_CLAIM_V1,
                    CAPABILITY_MANAGER_OPERATION_RESULT_V1,
                    "manager_future_v9",
                ] {
                    assert!(
                        hello.supports(capability),
                        "old hello DTO lost {capability}"
                    );
                }
            }
            other => panic!("{name}: unexpected result {other:?}"),
        }
    }

    let record_null = &results["record_null"];
    assert!(record_null.record.is_none());
    assert_eq!(
        record_null.operation_id.as_str(),
        "10000000000000000000000000000004"
    );

    let accepted = &results["register_accepted"];
    assert!(accepted.validate().is_ok());
    let accepted_record = accepted.record.as_ref().unwrap();
    assert_eq!(accepted_record.state, STATE_ACCEPTED);
    assert!(accepted_record.completed_revision.is_none());
    assert!(accepted_record.result_code.is_empty());
    assert!(accepted_record.candidate.is_none());
    assert_eq!(accepted_record.binding.kind(), "custom");
    assert!(matches!(
        accepted_record.binding,
        CoordinationBinding::Custom(_)
    ));

    let completed = results["register_completed"].record.as_ref().unwrap();
    assert_eq!(
        completed.completed_revision.as_ref().unwrap().as_str(),
        "9007199254740995"
    );
    assert_eq!(completed.result_code, RESULT_CUSTOM_REGISTERED);
    let candidate = completed.candidate.as_ref().unwrap();
    assert!(!candidate.auto_eligible);
    assert_eq!(candidate.formats.migration_ledger_sha256, "f".repeat(64));

    let failed = results["register_failed"].record.as_ref().unwrap();
    assert_eq!(failed.state, STATE_FAILED);
    assert_eq!(failed.result_code, RESULT_CUSTOM_REGISTRATION_ABANDONED);
    assert_ne!(failed.result_code, RESULT_CUSTOM_REGISTRATION_CANCELLED);
    assert!(failed.completed_revision.is_some());
    assert!(failed.candidate.is_none());

    let claimed = results["handoff_claimed"].record.as_ref().unwrap();
    assert_eq!(claimed.state, STATE_CLAIMED);
    assert!(claimed.completed_revision.is_none());
    assert!(claimed.candidate.is_none());
    assert_eq!(claimed.binding.kind(), "handoff");
    assert!(matches!(claimed.binding, CoordinationBinding::Handoff(_)));

    let handoff_completed = results["handoff_completed"].record.as_ref().unwrap();
    assert_eq!(handoff_completed.result_code, RESULT_HANDOFF_COMPLETED);
    assert_eq!(
        handoff_completed
            .completed_revision
            .as_ref()
            .unwrap()
            .as_str(),
        "9007199254740995"
    );

    let invalid = CoordinationResult {
        method: Method::RegisterCustom.as_str().to_owned(),
        request_digest: "5868e4db806103995d6c0042fe4623e8f495e0c7d0eec34a3945d403c6eb3857"
            .to_owned(),
        expected_revision: Revision::from_u64(1),
        accepted_revision: Revision::from_u64(2),
        state: STATE_CLAIMED.to_owned(),
        completed_revision: None,
        result_code: String::new(),
        binding: CoordinationBinding::Custom(CustomOperationBinding {
            kind: "custom".to_owned(),
            snapshot_ref: OperationId::parse("10000000000000000000000000000001").unwrap(),
            snapshot_sha256: "1".repeat(64),
            settings_revision: Revision::from_u64(0),
        }),
        candidate: None,
    };
    assert_eq!(invalid.validate(), Err(Code::InvalidRequest));
}

#[test]
fn manager_coord_wire_result_encoding() {
    let valid = operation_result_case("register_accepted");
    assert!(valid.validate().is_ok());
    assert!(serde_json::to_vec(&valid).is_ok());
    let valid_reply = Reply::success(
        OperationId::parse("10000000000000000000000000000003").unwrap(),
        ReplyResult::OperationResult(valid),
    );
    let encoded = valid_reply.to_bytes().unwrap();
    assert!(decode_reply(&encoded).is_ok());

    let mut claimed = operation_result_case("register_accepted");
    claimed.record.as_mut().unwrap().state = STATE_CLAIMED.to_owned();

    let completed = operation_result_case("register_completed");
    let mut missing_revision = completed.clone();
    missing_revision.record.as_mut().unwrap().completed_revision = None;

    let mut ineligible = completed;
    ineligible
        .record
        .as_mut()
        .unwrap()
        .candidate
        .as_mut()
        .unwrap()
        .auto_eligible = true;

    let mut wrong_query = operation_result_case("register_accepted");
    wrong_query.operation_id = OperationId::parse("10000000000000000000000000000002").unwrap();

    let cases = [
        ("register_claimed", claimed, true),
        ("completed_missing_revision", missing_revision, true),
        ("candidate_auto_eligible", ineligible, true),
        ("wrong_query_binding", wrong_query, false),
    ];
    for (name, result, record_invalid) in cases {
        assert_eq!(result.validate(), Err(Code::InvalidRequest), "{name}");
        if record_invalid {
            assert!(
                serde_json::to_vec(result.record.as_ref().unwrap()).is_err(),
                "{name}: invalid record serialized directly"
            );
        }
        assert!(
            serde_json::to_vec(&result).is_err(),
            "{name}: invalid operation result serialized directly"
        );
        let reply = Reply::success(
            OperationId::parse("10000000000000000000000000000003").unwrap(),
            ReplyResult::OperationResult(result),
        );
        assert!(
            reply.to_bytes().is_err(),
            "{name}: invalid result crossed the reply transport"
        );
        assert!(
            serde_json::to_vec(&reply).is_err(),
            "{name}: invalid result crossed serde reply encoding"
        );
    }
}

#[test]
fn manager_coord_wire_digest() {
    let fixture = coordination_fixture("digests.json");
    let mut seen = HashMap::new();
    for case in cases(&fixture, "cases") {
        let name = case["name"].as_str().unwrap();
        let request = decode_request(&raw_of(&case)).unwrap();
        let digest = request.coordination_digest().unwrap();
        assert_eq!(digest, case["sha256"].as_str().unwrap(), "{name}");
        assert_eq!(
            canonical_request_bytes(&request).unwrap(),
            case["canonical"].as_str().unwrap().as_bytes(),
            "{name}: canonical bytes"
        );
        if let Some(previous) = seen.insert(request.id.as_str().to_owned(), digest.clone()) {
            assert_ne!(previous, digest, "{name}: same ID reused one digest");
        }
    }

    for legacy in cases(&fixture, "legacy") {
        let file = legacy["file"].as_str().unwrap();
        let raw = legacy_wire(file);
        let request = decode_request(&raw).unwrap();
        assert_eq!(
            request.coordination_digest().unwrap(),
            legacy["sha256"].as_str().unwrap(),
            "{file}"
        );
        let roundtrip: serde_json::Value =
            serde_json::from_slice(&request.to_bytes().unwrap()).unwrap();
        assert_eq!(
            roundtrip,
            serde_json::from_slice::<serde_json::Value>(&raw).unwrap(),
            "{file}: old request shape changed"
        );
    }
}

#[test]
fn manager_coord_wire_legacy() {
    for name in [
        "hello-response.json",
        "status-command-results.json",
        "force-stop-accepted.json",
        "revision-conflict.json",
        "legacy-hello-response.json",
    ] {
        let raw = legacy_wire(name);
        let reply = decode_reply(&raw).unwrap_or_else(|error| panic!("{name}: {error}"));
        let roundtrip: serde_json::Value =
            serde_json::from_slice(&reply.to_bytes().unwrap()).unwrap();
        assert_eq!(
            roundtrip,
            serde_json::from_slice::<serde_json::Value>(&raw).unwrap(),
            "{name}: old reply bytes/shape changed"
        );
    }

    match decode_reply(&legacy_wire("status-command-results.json"))
        .unwrap()
        .result
        .unwrap()
    {
        ReplyResult::Status(status) => {
            for receipt in &status.status.recent_commands {
                assert!(
                    matches!(receipt.state.as_str(), "accepted" | "completed" | "failed"),
                    "legacy receipt received a coordination state"
                );
                assert_ne!(receipt.result_code, RESULT_CUSTOM_REGISTERED);
            }
        }
        other => panic!("not old status: {other:?}"),
    }
}

#[test]
fn manager_coord_recovery_selection_fixture_is_strict() {
    use super::recovery::decode_manager_recovery;
    let fixture = coordination_fixture("recovery-selection.json");
    let accepted = cases(&fixture, "accepted");
    assert_eq!(accepted.len(), 6);
    for case in accepted {
        let name = case["name"].as_str().unwrap_or("<unnamed>");
        let selection = decode_manager_recovery(&raw_of(&case))
            .unwrap_or_else(|error| panic!("{name}: {error:?}"));
        assert!(selection.validate().is_ok(), "{name}");
    }
    let invalid = cases(&fixture, "invalid");
    assert_eq!(invalid.len(), 35);
    for case in invalid {
        let name = case["name"].as_str().unwrap_or("<unnamed>");
        assert_eq!(
            decode_manager_recovery(&raw_of(&case))
                .err()
                .map(|error| error.code),
            Some(Code::InvalidRequest),
            "{name}"
        );
    }

    // A complete binding is learned before the candidate. A later candidate
    // failure must keep the original accepted operation ID.
    let case = cases(&fixture, "accepted")
        .into_iter()
        .find(|case| case["name"] == "handoff_accepted")
        .unwrap();
    let mut broken: serde_json::Value = serde_json::from_slice(&raw_of(&case)).unwrap();
    let expected_id = broken["handoff"]["operation_id"]
        .as_str()
        .unwrap()
        .to_owned();
    broken["candidate"]["candidate_id"] = serde_json::json!("not-the-build");
    let error = decode_manager_recovery(&serde_json::to_vec(&broken).unwrap()).unwrap_err();
    assert_eq!(
        error.request_id.as_ref().map(OperationId::as_str),
        Some(expected_id.as_str())
    );
}
