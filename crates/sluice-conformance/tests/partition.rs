//! Corpus-partition regressions.
//!
//! A copied corpus proves that exact manifest deferrals extend the conversation
//! partition without changing the executed set, and that a manifest which
//! disagrees with the inventory still fails. The synthetic fixtures are
//! header-only deferral candidates written to a temporary copy; no corpus file
//! in the repository is edited.

use std::collections::BTreeSet;
use std::fs;
use std::path::{Path, PathBuf};
use std::sync::atomic::{AtomicU64, Ordering};

use sluice_conformance::runner;

static NEXT: AtomicU64 = AtomicU64::new(0);

fn temp_root(name: &str) -> PathBuf {
    let root = std::env::temp_dir().join(format!(
        "sluice-conformance-partition-{name}-{}-{}",
        std::process::id(),
        NEXT.fetch_add(1, Ordering::Relaxed)
    ));
    let _ = fs::remove_dir_all(&root);
    fs::create_dir_all(&root).unwrap();
    root
}

fn copy_tree(from: &Path, to: &Path) {
    fs::create_dir_all(to).unwrap();
    for item in fs::read_dir(from).unwrap() {
        let item = item.unwrap();
        let target = to.join(item.file_name());
        if item.file_type().unwrap().is_dir() {
            copy_tree(&item.path(), &target);
        } else {
            fs::copy(item.path(), &target).unwrap();
        }
    }
}

fn corpus_copy(name: &str) -> PathBuf {
    let root = temp_root(name);
    copy_tree(&runner::corpus_root(), &root);
    root
}

fn write_synthetic_fixture(root: &Path, kind: &str, id: &str) {
    let body = format!(
        "{{\n  \"format\": 1,\n  \"kind\": \"{kind}\",\n  \"id\": \"{id}\",\n  \"description\": \"synthetic header-only deferral candidate.\"\n}}\n"
    );
    fs::write(root.join(kind).join(format!("{id}.json")), body).unwrap();
}

fn add_deferrals(root: &Path, ids: &[&str]) {
    let path = root.join("unimplemented-rust.json");
    let text = fs::read_to_string(&path).unwrap();
    let mut body = text
        .trim()
        .strip_suffix(']')
        .expect("the Rust manifest must be a JSON array")
        .trim_end()
        .to_owned();
    if !body.ends_with('[') {
        body.push(',');
    }
    for (index, id) in ids.iter().enumerate() {
        if index > 0 {
            body.push(',');
        }
        body.push_str(&format!(
            "\n  {{\"id\": \"{id}\", \"reason\": \"deferred by the partition regression\"}}"
        ));
    }
    body.push_str("\n]\n");
    fs::write(path, body).unwrap();
}

#[test]
fn exact_manifest_deferrals_extend_the_conversation_partition() {
    let root = corpus_copy("deferrals");
    let base = runner::load(&root).expect("load the copied corpus");
    let base_report = runner::replay_conversations(&base);
    assert!(
        base_report.failures.is_empty(),
        "{} failure(s) in the copied corpus:\n{}",
        base_report.failures.len(),
        base_report.failures.join("\n")
    );
    let base_executed: BTreeSet<String> = base_report.executed.iter().cloned().collect();
    let base_skipped: BTreeSet<String> = base_report.skipped.keys().cloned().collect();

    let ids = [
        "request-synthetic-deferred-text",
        "response-synthetic-deferred-text",
        "error-synthetic-deferred-422",
    ];
    for (kind, id) in ["request", "response", "error"].iter().zip(ids) {
        write_synthetic_fixture(&root, kind, id);
    }
    add_deferrals(&root, &ids);

    let loaded = runner::load(&root).expect("load the extended corpus");
    let report = runner::replay_conversations(&loaded);
    assert!(
        report.failures.is_empty(),
        "{} failure(s) in the extended corpus:\n{}",
        report.failures.len(),
        report.failures.join("\n")
    );
    let executed: BTreeSet<String> = report.executed.iter().cloned().collect();
    let skipped: BTreeSet<String> = report.skipped.keys().cloned().collect();
    assert_eq!(
        executed.len(),
        report.executed.len(),
        "duplicate replayed IDs: {:?}",
        report.executed
    );
    assert_eq!(
        executed, base_executed,
        "deferring new fixtures must not change the executed set"
    );
    let mut expected_skipped = base_skipped;
    expected_skipped.extend(ids.iter().map(|id| (*id).to_owned()));
    assert_eq!(skipped, expected_skipped);
    assert_eq!(
        report.executed.len() + report.skipped.len(),
        base_report.executed.len() + base_report.skipped.len() + ids.len(),
        "deferred fixtures must extend the total without being replayed"
    );
    eprintln!(
        "partition regression: {} replayed + {} deferred -> {} replayed + {} deferred",
        base_report.executed.len(),
        base_report.skipped.len(),
        report.executed.len(),
        report.skipped.len()
    );
    fs::remove_dir_all(root).ok();
}

#[test]
fn a_manifest_entry_for_a_non_conversation_fixture_still_fails() {
    let root = corpus_copy("cross-family");
    add_deferrals(&root, &["request-decision-same-system-one-text"]);

    let loaded = runner::load(&root).expect("the ID is in the inventory");
    let report = runner::replay_conversations(&loaded);
    assert!(
        report
            .failures
            .iter()
            .any(|failure| failure.contains("is not a conversation fixture")),
        "a decision deferral must fail family validation: {:?}",
        report.failures
    );
    fs::remove_dir_all(root).ok();
}

#[test]
fn a_manifest_entry_for_a_missing_fixture_still_fails_to_load() {
    let root = corpus_copy("stale");
    add_deferrals(&root, &["request-synthetic-missing"]);

    let error = match runner::load(&root) {
        Ok(_) => panic!("a stale deferral must fail"),
        Err(error) => error,
    };
    assert!(
        error.contains("is not a conformance fixture"),
        "unexpected stale-entry error: {error}"
    );
    fs::remove_dir_all(root).ok();
}
