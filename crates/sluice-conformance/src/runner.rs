//! Corpus orchestration shared by the test entry point.
//!
//! One inventory is read, both language manifests are validated against it,
//! and only the Rust manifest removes cases. The report deliberately keeps
//! every skipped ID and every failure so the test can reject a stale entry, a
//! silent skip or a cross-family grant instead of stopping at the first one.

use std::collections::{BTreeMap, BTreeSet};
use std::path::{Path, PathBuf};

use sluice_decision::Protocol;

use crate::conversation;
use crate::fixture::{self, Case};
use crate::inventory::{self, Entry, Header, SkipPlan};
use crate::json::Json;
use crate::replay;
use crate::setup::{self, Setup};

/// Five OpenAI-ingress request cases became unreachable when their upstream
/// schemas could not express the required OpenAI usage counters; the three
/// pair-level cases now replay as preflight refusals instead.
pub const EXPECTED_DECISION_CASES: usize = 72;
pub const EXPECTED_CONVERSATION_CASES: usize = 185;
pub const EXPECTED_CONVERSATION_EXECUTED: usize = 123;
pub const EXPECTED_CONVERSATION_SKIPPED: usize = 62;

pub struct Loaded {
    pub entries: Vec<Entry>,
    pub rust_skip: SkipPlan,
    pub go_skip: SkipPlan,
    pub setup: Setup,
}

#[derive(Debug, Default)]
pub struct Report {
    pub executed: Vec<String>,
    pub skipped: BTreeMap<String, String>,
    pub failures: Vec<String>,
}

impl Report {
    pub fn ok(&self) -> bool {
        self.failures.is_empty()
    }
}

pub fn corpus_root() -> PathBuf {
    Path::new(env!("CARGO_MANIFEST_DIR")).join("../../testdata/conformance")
}

pub fn load(root: &Path) -> Result<Loaded, String> {
    let entries = inventory::load(root)?;
    let known: BTreeSet<String> = entries
        .iter()
        .map(|entry| entry.header.id.clone())
        .collect();
    let go_skip = inventory::load_manifest(&root.join("unimplemented-go.json"), &known)?;
    let rust_skip = inventory::load_manifest(&root.join("unimplemented-rust.json"), &known)?;
    let setup = setup::load(&root.join("setup/decision-routes.json"), &known)?;
    Ok(Loaded {
        entries,
        rust_skip,
        go_skip,
        setup,
    })
}

/// Replay every decision case and verify the decision inventory, setup plan and
/// Rust manifest describe it exactly.
pub fn replay_decisions(loaded: &Loaded) -> Report {
    let mut report = Report::default();
    let mut decision_ids = BTreeSet::new();

    for entry in &loaded.entries {
        if !is_decision_entry(entry, &mut report.failures) {
            continue;
        }
        decision_ids.insert(entry.header.id.clone());
        if loaded.rust_skip.contains_key(&entry.header.id) {
            report.failures.push(format!(
                "{}: a decision fixture must not be deferred in Rust",
                entry.header.id
            ));
            continue;
        }
        match fixture::decode(entry) {
            Ok(case) => {
                let case_id = case.id().to_owned();
                let grants = loaded.setup.grants(&case_id);
                for failure in replay::replay(&case, &grants) {
                    report.failures.push(format!("{case_id}: {failure}"));
                }
                report.executed.push(case_id);
            }
            Err(error) => report.failures.push(error),
        }
    }

    if decision_ids.len() != EXPECTED_DECISION_CASES {
        report.failures.push(format!(
            "decision corpus has {} cases, expected {EXPECTED_DECISION_CASES}",
            decision_ids.len()
        ));
    }
    if report.executed.len() != decision_ids.len() {
        report.failures.push(format!(
            "decision corpus replayed {} of {} cases",
            report.executed.len(),
            decision_ids.len()
        ));
    }

    for id in loaded.setup.ids() {
        if !decision_ids.contains(id) {
            report.failures.push(format!(
                "{id}: setup entry is not a decision fixture (dead or cross-family)"
            ));
        }
        if report.skipped.contains_key(id) {
            report
                .failures
                .push(format!("{id}: setup entry targets a deferred fixture"));
        }
    }
    report
}

/// Replay every unskipped conversation case through the imported pure
/// conversions and verify the Rust manifest is the exact remaining deferral.
pub fn replay_conversations(loaded: &Loaded) -> Report {
    let mut report = Report::default();
    let mut conversation_ids = BTreeSet::new();

    for entry in &loaded.entries {
        if is_decision_entry(entry, &mut report.failures) {
            continue;
        }
        conversation_ids.insert(entry.header.id.clone());
        if let Some(reason) = loaded.rust_skip.get(&entry.header.id) {
            report
                .skipped
                .insert(entry.header.id.clone(), reason.clone());
            continue;
        }
        match fixture::decode(entry) {
            Ok(case) => {
                let case_id = case.id().to_owned();
                for failure in conversation::replay(&case) {
                    report.failures.push(format!("{case_id}: {failure}"));
                }
                report.executed.push(case_id);
            }
            Err(error) => report.failures.push(error),
        }
    }

    let executed: BTreeSet<String> = report.executed.iter().cloned().collect();
    let skipped: BTreeSet<String> = report.skipped.keys().cloned().collect();
    for id in &conversation_ids {
        if loaded.rust_skip.contains_key(id) {
            continue;
        }
        if !executed.contains(id) {
            report
                .failures
                .push(format!("{id}: a conversation fixture was not replayed"));
        }
    }
    for id in loaded.rust_skip.keys() {
        if !conversation_ids.contains(id) {
            report.failures.push(format!(
                "{id}: Rust skip entry is not a conversation fixture"
            ));
        }
    }
    if executed.len() + skipped.len() != conversation_ids.len() {
        report.failures.push(format!(
            "conversation corpus partition has {} executed + {} deferred != {} cases",
            executed.len(),
            skipped.len(),
            conversation_ids.len()
        ));
    }
    if conversation_ids.len() != EXPECTED_CONVERSATION_CASES {
        report.failures.push(format!(
            "conversation corpus has {} cases, expected {EXPECTED_CONVERSATION_CASES}",
            conversation_ids.len()
        ));
    }
    if executed.len() != EXPECTED_CONVERSATION_EXECUTED {
        report.failures.push(format!(
            "conversation corpus replayed {} cases, expected {EXPECTED_CONVERSATION_EXECUTED}",
            executed.len()
        ));
    }
    if skipped.len() != EXPECTED_CONVERSATION_SKIPPED {
        report.failures.push(format!(
            "conversation corpus deferred {} cases, expected {EXPECTED_CONVERSATION_SKIPPED}",
            skipped.len()
        ));
    }
    for (id, reason) in &report.skipped {
        if reason.trim().is_empty() {
            report
                .failures
                .push(format!("{id}: skip reason must not be blank"));
        }
    }
    report
}

/// A non-strict hint used to prove a decision fixture was not hidden in the
/// conversation skip list. The strict case decoder remains the authority for
/// fields and shape.
fn is_decision_entry(entry: &Entry, failures: &mut Vec<String>) -> bool {
    let value = match Json::parse(&entry.raw) {
        Ok(value) => value,
        Err(error) => {
            failures.push(format!("{}: {error}", entry.path.display()));
            return false;
        }
    };
    let members = match value.as_object() {
        Some(members) => members,
        None => return false,
    };
    let mut found = false;
    for key in ["inbound", "target", "upstream", "client"] {
        if let Some(protocol) = members.get(key).and_then(Json::as_str) {
            if Protocol::from_id(protocol).is_none() {
                return false;
            }
            found = true;
        }
    }
    found
}

/// Re-exported so the test can name the stable header type without reaching
/// into a private module path.
pub type FixtureHeader = Header;

/// One inventory entry's exact case, decoded for a future conversation runner.
pub fn decode_entry(entry: &Entry) -> Result<Case, String> {
    fixture::decode(entry)
}
