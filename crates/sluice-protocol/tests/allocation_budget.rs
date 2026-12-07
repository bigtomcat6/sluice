// SPDX-License-Identifier: Apache-2.0
//! Allocation-byte regression guard for every supported directed conversion.
//!
//! The agent-shaped fixture is converted pairwise and the requested allocation
//! bytes are compared with a calibrated budget. `cargo test` and the Rust CI
//! job run this automatically. A change that allocates more than the measured
//! baseline plus 5% per conversion fails here, even though it is still
//! functionally correct. CPU time is intentionally not asserted: it is noisy
//! and is reported by `conversion_cost`.

mod support;

use sluice_protocol::Protocol;
use support::alloc::{measure, CountingAlloc};
use support::cost::{measure_request, measure_stream, warm_fixture};
use support::fixture;

#[global_allocator]
static ALLOC: CountingAlloc = CountingAlloc;

#[test]
fn allocator_counts_a_full_realloc_size_even_when_shrinking() {
    use std::alloc::{GlobalAlloc, Layout, System};

    let original = Layout::from_size_align(8, 1).expect("layout");
    let ptr = unsafe { System.alloc(original) };
    assert!(!ptr.is_null());
    let (shrunk, stats) = measure(|| unsafe { CountingAlloc.realloc(ptr, original, 4) });
    assert!(!shrunk.is_null());
    assert_eq!(stats.count, 1, "realloc counts as an allocation call");
    assert_eq!(stats.realloc_count, 1);
    assert_eq!(stats.alloc_count, 0);
    assert_eq!(
        stats.bytes, 4,
        "a shrinking realloc counts its full new size"
    );
    assert_eq!(
        stats.growth_bytes, 0,
        "a shrinking realloc has no positive growth"
    );

    let current = Layout::from_size_align(4, 1).expect("layout");
    let (same, stats) = measure(|| unsafe { CountingAlloc.realloc(shrunk, current, 4) });
    assert!(!same.is_null());
    assert_eq!(stats.count, 1);
    assert_eq!(
        stats.bytes, 4,
        "a same-size realloc counts its full new size"
    );
    assert_eq!(stats.growth_bytes, 0, "a same-size realloc does not grow");

    let grown_layout = Layout::from_size_align(4, 1).expect("layout");
    let (grown, stats) = measure(|| unsafe { CountingAlloc.realloc(same, grown_layout, 9) });
    assert!(!grown.is_null());
    assert_eq!(stats.bytes, 9);
    assert_eq!(
        stats.growth_bytes, 5,
        "a growing realloc contributes only its positive delta"
    );
    let grown_layout = Layout::from_size_align(9, 1).expect("layout");
    unsafe { System.dealloc(grown, grown_layout) };
}

/// Measured request-conversion bytes (snapshot + decode + encode) plus 5%.
/// Recalibrated at the aggregate-agent fixture baseline on Rust 1.94.0.
const REQUEST_BUDGETS: &[(Protocol, Protocol, u64)] = &[
    (Protocol::OpenAiChat, Protocol::OpenAiResponses, 1025231),
    (Protocol::OpenAiChat, Protocol::AnthropicMessages, 3207946),
    (Protocol::OpenAiChat, Protocol::Gemini, 4697431),
    (Protocol::OpenAiChat, Protocol::Ollama, 2332859),
    (Protocol::OpenAiResponses, Protocol::OpenAiChat, 2705934),
    (
        Protocol::OpenAiResponses,
        Protocol::AnthropicMessages,
        3734403,
    ),
    (Protocol::OpenAiResponses, Protocol::Gemini, 5223888),
    (Protocol::OpenAiResponses, Protocol::Ollama, 2859316),
    (Protocol::AnthropicMessages, Protocol::OpenAiChat, 2784498),
    (
        Protocol::AnthropicMessages,
        Protocol::OpenAiResponses,
        1764715,
    ),
    (Protocol::AnthropicMessages, Protocol::Gemini, 5553569),
    (Protocol::AnthropicMessages, Protocol::Ollama, 3071881),
    (Protocol::Gemini, Protocol::OpenAiChat, 3536419),
    (Protocol::Gemini, Protocol::OpenAiResponses, 2517384),
    (Protocol::Gemini, Protocol::AnthropicMessages, 4816755),
    (Protocol::Gemini, Protocol::Ollama, 3824551),
    (Protocol::Ollama, Protocol::OpenAiChat, 2964724),
    (Protocol::Ollama, Protocol::OpenAiResponses, 1962959),
    (Protocol::Ollama, Protocol::AnthropicMessages, 4273879),
    (Protocol::Ollama, Protocol::Gemini, 5763363),
];

/// Measured stream-translator bytes for the 160-delta response plus 5%.
const STREAM_BUDGETS: &[(Protocol, Protocol, u64)] = &[
    (Protocol::OpenAiChat, Protocol::OpenAiResponses, 645406),
    (Protocol::OpenAiChat, Protocol::AnthropicMessages, 464670),
    (Protocol::OpenAiChat, Protocol::Gemini, 850320),
    (Protocol::OpenAiChat, Protocol::Ollama, 460442),
    (Protocol::OpenAiResponses, Protocol::OpenAiChat, 681194),
    (
        Protocol::OpenAiResponses,
        Protocol::AnthropicMessages,
        413550,
    ),
    (Protocol::OpenAiResponses, Protocol::Gemini, 799201),
    (Protocol::OpenAiResponses, Protocol::Ollama, 409323),
    (Protocol::AnthropicMessages, Protocol::OpenAiChat, 630039),
    (
        Protocol::AnthropicMessages,
        Protocol::OpenAiResponses,
        542432,
    ),
    (Protocol::AnthropicMessages, Protocol::Gemini, 746671),
    (Protocol::AnthropicMessages, Protocol::Ollama, 356769),
    (Protocol::Gemini, Protocol::OpenAiChat, 672008),
    (Protocol::Gemini, Protocol::OpenAiResponses, 2479329),
    (Protocol::Gemini, Protocol::AnthropicMessages, 880706),
    (Protocol::Gemini, Protocol::Ollama, 400187),
    (Protocol::Ollama, Protocol::OpenAiChat, 672069),
    (Protocol::Ollama, Protocol::OpenAiResponses, 2479355),
    (Protocol::Ollama, Protocol::AnthropicMessages, 880733),
    (Protocol::Ollama, Protocol::Gemini, 790075),
];

fn expected(budgets: &[(Protocol, Protocol, u64)], from: Protocol, to: Protocol) -> &u64 {
    budgets
        .iter()
        .find(|(source, target, _)| *source == from && *target == to)
        .map(|(_, _, budget)| budget)
        .unwrap_or_else(|| panic!("{}->{} has no budget", from.as_str(), to.as_str()))
}

fn assert_budget_table(budgets: &[(Protocol, Protocol, u64)]) {
    assert_eq!(
        budgets.len(),
        fixture::pairs().len(),
        "one budget per directed cross-protocol pair"
    );
    for (from, to) in fixture::pairs() {
        let _ = expected(budgets, from, to);
    }
}

#[test]
fn directed_request_conversions_stay_within_their_allocation_budget() {
    assert_budget_table(REQUEST_BUDGETS);
    fixture::assert_frozen_inputs();
    warm_fixture();
    let mut failures = Vec::new();
    for (from, to) in fixture::pairs() {
        let budget = *expected(REQUEST_BUDGETS, from, to);
        let stats = measure_request(from, to)
            .unwrap_or_else(|error| panic!("{}->{}: {error}", from.as_str(), to.as_str()));
        if stats.bytes > budget {
            let input = fixture::source_body(from).len() as f64;
            failures.push(format!(
                "{}->{} allocated {} bytes ({:.2}x input), budget {} ({:+.1}% over)",
                from.as_str(),
                to.as_str(),
                stats.bytes,
                stats.bytes as f64 / input,
                budget,
                (stats.bytes as f64 - budget as f64) * 100.0 / budget as f64,
            ));
        }
    }
    assert!(
        failures.is_empty(),
        "request conversion exceeded its allocation budget:\n{}",
        failures.join("\n")
    );
}

#[test]
fn directed_stream_conversions_stay_within_their_allocation_budget() {
    assert_budget_table(STREAM_BUDGETS);
    fixture::assert_frozen_inputs();
    warm_fixture();
    let mut failures = Vec::new();
    for (from, to) in fixture::pairs() {
        let budget = *expected(STREAM_BUDGETS, from, to);
        let (stats, _, _) = measure_stream(from, to)
            .unwrap_or_else(|error| panic!("{}->{}: {error}", from.as_str(), to.as_str()));
        if stats.bytes > budget {
            failures.push(format!(
                "{}->{} allocated {} bytes for {} deltas, budget {} ({:+.1}% over)",
                from.as_str(),
                to.as_str(),
                stats.bytes,
                fixture::STREAM_DELTAS,
                budget,
                (stats.bytes as f64 - budget as f64) * 100.0 / budget as f64,
            ));
        }
    }
    assert!(
        failures.is_empty(),
        "stream conversion exceeded its allocation budget:\n{}",
        failures.join("\n")
    );
}
