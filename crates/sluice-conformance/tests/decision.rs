use sluice_conformance::runner::{self, EXPECTED_DECISION_CASES};

#[test]
fn decision_corpus_replays_exactly() {
    let loaded = runner::load(&runner::corpus_root()).expect("load the conformance corpus");
    let report = runner::replay_decisions(&loaded);
    assert!(
        report.failures.is_empty(),
        "{} conformance failure(s) across {} replayed and {} deferred cases:\n{}",
        report.failures.len(),
        report.executed.len(),
        report.skipped.len(),
        report.failures.join("\n")
    );
    assert_eq!(
        report.executed.len(),
        EXPECTED_DECISION_CASES,
        "replayed decision cases: {:?}",
        report.executed
    );
    assert!(
        report.skipped.is_empty(),
        "decision cases must not be deferred: {:?}",
        report.skipped.keys().collect::<Vec<_>>()
    );

    // The four native System One cases must be executed, never deferred.
    for id in [
        "request-decision-same-system-one-text",
        "response-decision-same-system-one-choice",
        "error-decision-same-system-one-422",
        "error-decision-preflight-stream-field",
    ] {
        assert!(
            report.executed.iter().any(|executed| executed == id),
            "native System One case {id} was not replayed"
        );
        assert!(
            !loaded.rust_skip.contains_key(id),
            "native System One case {id} is deferred in Rust"
        );
    }
}

#[test]
fn rust_manifest_is_the_exact_conversation_deferral() {
    let loaded = runner::load(&runner::corpus_root()).expect("load the conformance corpus");
    let report = runner::replay_conversations(&loaded);
    assert!(
        report.failures.is_empty(),
        "{} conformance failure(s):\n{}",
        report.failures.len(),
        report.failures.join("\n")
    );
    let skipped: std::collections::BTreeSet<&str> =
        report.skipped.keys().map(String::as_str).collect();
    assert_eq!(
        skipped,
        loaded.rust_skip.keys().map(String::as_str).collect(),
        "the deferred IDs must be exactly the Rust manifest entries"
    );
    for (id, reason) in &loaded.rust_skip {
        assert!(!reason.trim().is_empty(), "{id}: blank skip reason");
        assert!(
            !loaded.setup.ids().any(|setup_id| setup_id == id),
            "{id}: a deferred fixture must not receive decision setup grants"
        );
    }
}

#[test]
fn conversation_corpus_replays_exactly() {
    let loaded = runner::load(&runner::corpus_root()).expect("load the conformance corpus");
    let report = runner::replay_conversations(&loaded);
    assert!(
        report.failures.is_empty(),
        "{} conversation failure(s) across {} replayed and {} deferred cases:\n{}",
        report.failures.len(),
        report.executed.len(),
        report.skipped.len(),
        report.failures.join("\n")
    );
    assert!(!report.executed.is_empty(), "no conversation case replayed");
    let executed: std::collections::BTreeSet<&str> =
        report.executed.iter().map(String::as_str).collect();
    assert_eq!(
        executed.len(),
        report.executed.len(),
        "duplicate replayed conversation IDs: {:?}",
        report.executed
    );
    for (id, reason) in &report.skipped {
        assert!(!reason.trim().is_empty(), "{id}: blank skip reason");
        assert!(
            !executed.contains(id.as_str()),
            "{id}: both replayed and deferred"
        );
    }
    assert_eq!(
        report.executed.len() + report.skipped.len(),
        loaded.entries.len() - EXPECTED_DECISION_CASES,
        "the partition must cover every non-decision fixture"
    );
}

#[test]
fn decision_setup_grants_only_the_documented_fixtures() {
    let loaded = runner::load(&runner::corpus_root()).expect("load the conformance corpus");
    let actual: std::collections::BTreeSet<&str> = loaded.setup.ids().map(String::as_str).collect();
    let expected: std::collections::BTreeSet<&str> = [
        // Inline image targets: the image media capability is explicit.
        "request-decision-gemini-decisions-to-openai-decisions-inline-png",
        "request-decision-gemini-decisions-to-system-one-inline-png",
        // TypeSafe/OpenRouter structured instructions and criteria.
        "request-decision-openrouter-decisions-to-system-one-binary-criteria",
        "request-decision-system-one-to-openrouter-decisions-binary-criteria",
        // A TypeSafe->OpenRouter box response also needs image and box support.
        "response-decision-system-one-to-openrouter-decisions-box",
        // Gemini success responses carry no model; the serving pin is exact.
        "response-decision-gemini-decisions-to-openrouter-decisions-noul",
        "response-decision-gemini-decisions-to-system-one-noul",
    ]
    .into_iter()
    .collect();
    assert_eq!(
        actual, expected,
        "the setup manifest must grant exactly the documented fixture IDs"
    );
}
