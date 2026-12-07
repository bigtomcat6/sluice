// SPDX-License-Identifier: Apache-2.0
//! Allocation-byte regression guard for every supported directed conversion.
//!
//! The agent-shaped fixture is converted pairwise and the requested allocation
//! bytes and operation counts are compared with calibrated budgets. `cargo
//! test` and the Rust CI job run this automatically. A change that allocates
//! more than the measured baseline plus 5% per conversion fails here, even
//! though it is still functionally correct. CPU time is intentionally not
//! asserted: it is noisy and is reported by `conversion_cost`.

mod support;

use sluice_protocol::Protocol;
use support::alloc::{measure, AllocStats, CountingAlloc};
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

/// One measured budget in the two byte modes plus allocation operations.
#[derive(Clone, Copy)]
struct Budget {
    /// `alloc`/`alloc_zeroed` sizes plus every full realloc `new_size`.
    bytes: u64,
    /// The same sizes plus only positive realloc growth.
    growth_bytes: u64,
    /// Every successful allocating operation, alloc and realloc.
    ops: u64,
}

/// Measured request-conversion cost (snapshot + decode + encode) plus 5%.
/// Calibrated at 69ee58c on Rust 1.94.0; the release and debug profiles record
/// the same bytes and operations. The bytes and counts are deterministic for
/// the locked dependency graph, so only a codec change can move them.
const REQUEST_BUDGETS: &[(Protocol, Protocol, Budget)] = &[
    (
        Protocol::OpenAiChat,
        Protocol::OpenAiResponses,
        Budget {
            bytes: 572_290,
            growth_bytes: 293_740,
            ops: 28,
        },
    ),
    (
        Protocol::OpenAiChat,
        Protocol::AnthropicMessages,
        Budget {
            bytes: 3_207_947,
            growth_bytes: 3_100_438,
            ops: 19_801,
        },
    ),
    (
        Protocol::OpenAiChat,
        Protocol::Gemini,
        Budget {
            bytes: 4_697_432,
            growth_bytes: 4_589_923,
            ops: 24_980,
        },
    ),
    (
        Protocol::OpenAiChat,
        Protocol::Ollama,
        Budget {
            bytes: 2_332_860,
            growth_bytes: 2_242_420,
            ops: 12_508,
        },
    ),
    (
        Protocol::OpenAiResponses,
        Protocol::OpenAiChat,
        Budget {
            bytes: 2_705_934,
            growth_bytes: 2_637_525,
            ops: 16_694,
        },
    ),
    (
        Protocol::OpenAiResponses,
        Protocol::AnthropicMessages,
        Budget {
            bytes: 3_734_404,
            growth_bytes: 3_648_926,
            ops: 26_059,
        },
    ),
    (
        Protocol::OpenAiResponses,
        Protocol::Gemini,
        Budget {
            bytes: 5_223_889,
            growth_bytes: 5_138_411,
            ops: 31_238,
        },
    ),
    (
        Protocol::OpenAiResponses,
        Protocol::Ollama,
        Budget {
            bytes: 2_859_317,
            growth_bytes: 2_790_908,
            ops: 18_766,
        },
    ),
    (
        Protocol::AnthropicMessages,
        Protocol::OpenAiChat,
        Budget {
            bytes: 735_170,
            growth_bytes: 469_406,
            ops: 1_416,
        },
    ),
    (
        Protocol::AnthropicMessages,
        Protocol::OpenAiResponses,
        Budget {
            bytes: 1_764_716,
            growth_bytes: 1_730_578,
            ops: 10_650,
        },
    ),
    (
        Protocol::AnthropicMessages,
        Protocol::Gemini,
        Budget {
            bytes: 5_553_570,
            growth_bytes: 5_485_295,
            ops: 32_376,
        },
    ),
    (
        Protocol::AnthropicMessages,
        Protocol::Ollama,
        Budget {
            bytes: 3_071_882,
            growth_bytes: 3_020_675,
            ops: 18_749,
        },
    ),
    (
        Protocol::Gemini,
        Protocol::OpenAiChat,
        Budget {
            bytes: 3_536_420,
            growth_bytes: 3_485_214,
            ops: 18_760,
        },
    ),
    (
        Protocol::Gemini,
        Protocol::OpenAiResponses,
        Budget {
            bytes: 2_517_385,
            growth_bytes: 2_483_247,
            ops: 12_737,
        },
    ),
    (
        Protocol::Gemini,
        Protocol::AnthropicMessages,
        Budget {
            bytes: 4_816_756,
            growth_bytes: 4_748_481,
            ops: 29_285,
        },
    ),
    (
        Protocol::Gemini,
        Protocol::Ollama,
        Budget {
            bytes: 3_824_552,
            growth_bytes: 3_773_346,
            ops: 20_837,
        },
    ),
    (
        Protocol::Ollama,
        Protocol::OpenAiChat,
        Budget {
            bytes: 2_964_725,
            growth_bytes: 2_913_518,
            ops: 17_625,
        },
    ),
    (
        Protocol::Ollama,
        Protocol::OpenAiResponses,
        Budget {
            bytes: 1_962_960,
            growth_bytes: 1_928_822,
            ops: 11_598,
        },
    ),
    (
        Protocol::Ollama,
        Protocol::AnthropicMessages,
        Budget {
            bytes: 4_273_880,
            growth_bytes: 4_205_604,
            ops: 28_377,
        },
    ),
    (
        Protocol::Ollama,
        Protocol::Gemini,
        Budget {
            bytes: 5_763_364,
            growth_bytes: 5_695_089,
            ops: 33_555,
        },
    ),
];

/// Measured cold-stream translator cost for the 160-delta response plus 5%.
/// Calibrated at 69ee58c on Rust 1.94.0 in both profiles.
const STREAM_BUDGETS: &[(Protocol, Protocol, Budget)] = &[
    (
        Protocol::OpenAiChat,
        Protocol::OpenAiResponses,
        Budget {
            bytes: 335_313,
            growth_bytes: 242_957,
            ops: 630,
        },
    ),
    (
        Protocol::OpenAiChat,
        Protocol::AnthropicMessages,
        Budget {
            bytes: 346_398,
            growth_bytes: 306_395,
            ops: 2_952,
        },
    ),
    (
        Protocol::OpenAiChat,
        Protocol::Gemini,
        Budget {
            bytes: 732_048,
            growth_bytes: 684_548,
            ops: 5_246,
        },
    ),
    (
        Protocol::OpenAiChat,
        Protocol::Ollama,
        Budget {
            bytes: 342_170,
            growth_bytes: 320_532,
            ops: 2_714,
        },
    ),
    (
        Protocol::OpenAiResponses,
        Protocol::OpenAiChat,
        Budget {
            bytes: 151_177,
            growth_bytes: 124_927,
            ops: 748,
        },
    ),
    (
        Protocol::OpenAiResponses,
        Protocol::AnthropicMessages,
        Budget {
            bytes: 413_550,
            growth_bytes: 347_843,
            ops: 3_132,
        },
    ),
    (
        Protocol::OpenAiResponses,
        Protocol::Gemini,
        Budget {
            bytes: 799_201,
            growth_bytes: 725_997,
            ops: 5_426,
        },
    ),
    (
        Protocol::OpenAiResponses,
        Protocol::Ollama,
        Budget {
            bytes: 409_323,
            growth_bytes: 361_981,
            ops: 2_893,
        },
    ),
    (
        Protocol::AnthropicMessages,
        Protocol::OpenAiChat,
        Budget {
            bytes: 85_238,
            growth_bytes: 84_600,
            ops: 576,
        },
    ),
    (
        Protocol::AnthropicMessages,
        Protocol::OpenAiResponses,
        Budget {
            bytes: 335_826,
            growth_bytes: 243_378,
            ops: 635,
        },
    ),
    (
        Protocol::AnthropicMessages,
        Protocol::Gemini,
        Budget {
            bytes: 731_887,
            growth_bytes: 684_295,
            ops: 5_248,
        },
    ),
    (
        Protocol::AnthropicMessages,
        Protocol::Ollama,
        Budget {
            bytes: 341_985,
            growth_bytes: 320_255,
            ops: 2_715,
        },
    ),
    (
        Protocol::Gemini,
        Protocol::OpenAiChat,
        Budget {
            bytes: 141_991,
            growth_bytes: 141_445,
            ops: 729,
        },
    ),
    (
        Protocol::Gemini,
        Protocol::OpenAiResponses,
        Budget {
            bytes: 1_686_296,
            growth_bytes: 1_375_884,
            ops: 12_314,
        },
    ),
    (
        Protocol::Gemini,
        Protocol::AnthropicMessages,
        Budget {
            bytes: 880_706,
            growth_bytes: 795_126,
            ops: 7_622,
        },
    ),
    (
        Protocol::Gemini,
        Protocol::Ollama,
        Budget {
            bytes: 400_187,
            growth_bytes: 378_549,
            ops: 2_877,
        },
    ),
    (
        Protocol::Ollama,
        Protocol::OpenAiChat,
        Budget {
            bytes: 142_052,
            growth_bytes: 141_506,
            ops: 733,
        },
    ),
    (
        Protocol::Ollama,
        Protocol::OpenAiResponses,
        Budget {
            bytes: 1_686_323,
            growth_bytes: 1_375_910,
            ops: 12_316,
        },
    ),
    (
        Protocol::Ollama,
        Protocol::AnthropicMessages,
        Budget {
            bytes: 880_733,
            growth_bytes: 795_153,
            ops: 7_625,
        },
    ),
    (
        Protocol::Ollama,
        Protocol::Gemini,
        Budget {
            bytes: 790_075,
            growth_bytes: 742_575,
            ops: 5_411,
        },
    ),
];

fn expected(budgets: &[(Protocol, Protocol, Budget)], from: Protocol, to: Protocol) -> Budget {
    budgets
        .iter()
        .find(|(source, target, _)| *source == from && *target == to)
        .map(|(_, _, budget)| *budget)
        .unwrap_or_else(|| panic!("{}->{} has no budget", from.as_str(), to.as_str()))
}

fn assert_budget_table(budgets: &[(Protocol, Protocol, Budget)]) {
    assert_eq!(
        budgets.len(),
        fixture::pairs().len(),
        "one budget per directed cross-protocol pair"
    );
    for (from, to) in fixture::pairs() {
        let _ = expected(budgets, from, to);
    }
}

fn budget_failures(
    conversion: impl std::fmt::Display,
    stats: AllocStats,
    budget: Budget,
) -> Vec<String> {
    let mut failures = Vec::new();
    for (metric, actual, allowed) in [
        ("full bytes", stats.bytes, budget.bytes),
        ("growth bytes", stats.growth_bytes, budget.growth_bytes),
        ("allocation operations", stats.count, budget.ops),
    ] {
        if actual > allowed {
            failures.push(format!(
                "{conversion} {metric} {actual}, budget {allowed} ({:+.1}% over)",
                (actual as f64 - allowed as f64) * 100.0 / allowed as f64,
            ));
        }
    }
    failures
}

#[test]
fn directed_request_conversions_stay_within_their_allocation_budget() {
    assert_budget_table(REQUEST_BUDGETS);
    fixture::assert_frozen_inputs();
    warm_fixture();
    let mut failures = Vec::new();
    for (from, to) in fixture::pairs() {
        let budget = expected(REQUEST_BUDGETS, from, to);
        let stats = measure_request(from, to)
            .unwrap_or_else(|error| panic!("{}->{}: {error}", from.as_str(), to.as_str()));
        failures.extend(budget_failures(
            format!("{}->{}", from.as_str(), to.as_str()),
            stats,
            budget,
        ));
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
        let budget = expected(STREAM_BUDGETS, from, to);
        let (stats, _, _) = measure_stream(from, to)
            .unwrap_or_else(|error| panic!("{}->{}: {error}", from.as_str(), to.as_str()));
        failures.extend(budget_failures(
            format!("{}->{} stream", from.as_str(), to.as_str()),
            stats,
            budget,
        ));
    }
    assert!(
        failures.is_empty(),
        "stream conversion exceeded its allocation budget:\n{}",
        failures.join("\n")
    );
}
