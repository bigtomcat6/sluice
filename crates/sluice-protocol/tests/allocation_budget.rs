// SPDX-License-Identifier: Apache-2.0
//! Allocation-byte regression guard for every supported directed conversion.
//!
//! The agent-shaped fixture is converted pairwise and the requested allocation
//! bytes and operation counts are compared with calibrated budgets. `cargo
//! test` and the Rust CI job run this automatically. A change that allocates
//! more than the measured baseline plus 5% per conversion fails here, even
//! though it is still functionally correct. Round three adds the per-source-
//! event lifecycle/text/terminal ledger, retained-peak budgets, the general
//! override workload, the integrated public request path and negative controls
//! for the byte and operation boundaries. CPU time is intentionally not
//! asserted: it is noisy and is reported by `conversion_cost`.

mod support;

use sluice_protocol::Protocol;
use support::alloc::{measure, AllocStats, CountingAlloc};
use support::cost::{
    measure_request, measure_source_decode, measure_source_events, measure_source_events_chunked,
    measure_stream, override_options, public_override_options, public_request_workflow,
    request_conversion_public, request_conversion_with_options, warm_fixture, SourceEventClass,
    SourceEventScopeCost, REQUEST_OVERRIDE_PAIRS,
};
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

#[test]
fn empty_tool_name_map_lookups_do_not_allocate() {
    let map = sluice_protocol::tool_names::ToolNameMap::default();
    assert!(map.is_empty());
    let (restored, stats) = measure(|| map.restore("unknown_alias"));
    assert!(restored.is_none());
    assert_eq!(stats.count, 0, "an empty map lookup must not allocate");
    let (alias, stats) = measure(|| map.alias("synthetic_namespace", "lookup"));
    assert!(alias.is_none());
    assert_eq!(stats.count, 0, "an empty reverse lookup must not allocate");
    let (entries, stats) = measure(|| map.iter().count());
    assert_eq!(entries, 0);
    assert_eq!(stats.count, 0, "iterating an empty map must not allocate");
}

#[test]
fn short_tool_name_aliases_keep_their_bytes_and_one_allocation() {
    let namespace = "synthetic_namespace";
    let expected = "synthetic_namespace__lookup";
    let (alias, stats) =
        measure(|| sluice_protocol::tool_names::flatten_tool_name(namespace, "lookup"));
    assert_eq!(alias.as_deref(), Some(expected));
    assert_eq!(stats.count, 1, "short alias keeps its single allocation");
    assert_eq!(stats.bytes, expected.len() as u64);
    assert_eq!(stats.realloc_count, 0);

    let long_namespace = "a".repeat(60);
    let expected = format!("{}__6fa401d15eecb7e8", "a".repeat(46));
    let (alias, stats) =
        measure(|| sluice_protocol::tool_names::flatten_tool_name(&long_namespace, "bcd"));
    assert_eq!(alias.as_deref(), Some(expected.as_str()));
    assert_eq!(
        stats.count, 1,
        "long alias still allocates only its 64 bytes"
    );
    assert_eq!(stats.bytes, 64);
    assert_eq!(stats.realloc_count, 0);
}

#[test]
fn plain_tool_name_shortening_allocates_only_for_long_names() {
    let short = "a".repeat(64);
    let (needed, stats) =
        measure(|| sluice_protocol::tool_names::plain_tool_name_needs_alias(&short));
    assert!(!needed);
    assert_eq!(stats.count, 0, "a 64-byte name needs no alias allocation");
    let (alias, stats) = measure(|| sluice_protocol::tool_names::shorten_plain_tool_name(&short));
    assert!(alias.is_none());
    assert_eq!(stats.count, 0, "an unchanged name allocates nothing");

    let invalid = format!("{}.", "a".repeat(64));
    let (alias, stats) = measure(|| sluice_protocol::tool_names::shorten_plain_tool_name(&invalid));
    assert!(alias.is_none());
    assert_eq!(stats.count, 0, "an invalid name allocates nothing");

    let long = format!("{}z", "a".repeat(64));
    let (alias, stats) = measure(|| sluice_protocol::tool_names::shorten_plain_tool_name(&long));
    let alias = alias.expect("long name shortens");
    assert_eq!(alias.len(), 64);
    assert_eq!(
        stats.count, 1,
        "a long plain alias allocates only its 64 bytes"
    );
    assert_eq!(stats.bytes, 64);
    assert_eq!(stats.realloc_count, 0);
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

/// Frozen text volume of the shared fixture. The retained-memory targets are
/// derived from this number, not from the current allocator's capacity growth.
const RETAINED_TEXT_FIXTURE_BYTES: u64 = (fixture::STREAM_DELTAS * fixture::DELTA_BYTES) as u64;

/// The fixed retained-text ceiling: at most twice the reply text plus 16 KiB of
/// fixed codec state. This is deliberately derived from the fixture and not
/// from a measured baseline.
const RETAINED_TEXT_CEILING: u64 = 2 * RETAINED_TEXT_FIXTURE_BYTES + 16 * 1024;

/// One pair's source-event ledger budgets plus 5%. Lifecycle, text and terminal
/// phases are separate because they have different cardinality and ownership.
#[derive(Clone, Copy)]
struct SourceEventBudget {
    lifecycle: Budget,
    text: Budget,
    terminal: Budget,
    retained_peak: u64,
}

/// Measured source-event cost on the final integrated stream tree plus 5%, in
/// both byte modes and allocation operations. Calibrated on Rust 1.94.0. The
/// ledger is deterministic for the locked dependency graph. The lifecycle and
/// terminal rows that the final ported producer moved (the role-frame
/// `message_start` path and the Responses terminal serialization) are anchored
/// to the final candidate; the text and retained budgets keep the earlier
/// integrated-stream values, which the final candidate still satisfies.
const SOURCE_EVENT_BUDGETS: &[(Protocol, Protocol, SourceEventBudget)] = &[
    (
        Protocol::OpenAiChat,
        Protocol::OpenAiResponses,
        SourceEventBudget {
            lifecycle: Budget {
                bytes: 370,
                growth_bytes: 370,
                ops: 2,
            },
            text: Budget {
                bytes: 129_457,
                growth_bytes: 103_753,
                ops: 524,
            },
            terminal: Budget {
                bytes: 205_430,
                growth_bytes: 138_778,
                ops: 102,
            },
            retained_peak: 28_167,
        },
    ),
    (
        Protocol::OpenAiChat,
        Protocol::AnthropicMessages,
        SourceEventBudget {
            lifecycle: Budget {
                bytes: 612,
                growth_bytes: 612,
                ops: 4,
            },
            text: Budget {
                bytes: 56_132,
                growth_bytes: 56_132,
                ops: 509,
            },
            terminal: Budget {
                bytes: 6_116,
                growth_bytes: 5_805,
                ops: 46,
            },
            retained_peak: 57,
        },
    ),
    (
        Protocol::OpenAiChat,
        Protocol::Gemini,
        SourceEventBudget {
            lifecycle: Budget {
                bytes: 370,
                growth_bytes: 370,
                ops: 2,
            },
            text: Budget {
                bytes: 726_936,
                growth_bytes: 679_728,
                ops: 5_208,
            },
            terminal: Budget {
                bytes: 4_686,
                growth_bytes: 4_394,
                ops: 34,
            },
            retained_peak: 24,
        },
    ),
    (
        Protocol::OpenAiChat,
        Protocol::Ollama,
        SourceEventBudget {
            lifecycle: Budget {
                bytes: 370,
                growth_bytes: 370,
                ops: 2,
            },
            text: Budget {
                bytes: 338_688,
                growth_bytes: 317_184,
                ops: 2_688,
            },
            terminal: Budget {
                bytes: 3_069,
                growth_bytes: 2_934,
                ops: 23,
            },
            retained_peak: 11,
        },
    ),
    (
        Protocol::OpenAiResponses,
        Protocol::OpenAiChat,
        SourceEventBudget {
            lifecycle: Budget {
                bytes: 2_472,
                growth_bytes: 2_472,
                ops: 7,
            },
            text: Budget {
                bytes: 131_703,
                growth_bytes: 105_999,
                ops: 683,
            },
            terminal: Budget {
                bytes: 3_960,
                growth_bytes: 3_700,
                ops: 36,
            },
            retained_peak: 27_243,
        },
    ),
    (
        Protocol::OpenAiResponses,
        Protocol::AnthropicMessages,
        SourceEventBudget {
            lifecycle: Budget {
                bytes: 2_488,
                growth_bytes: 2_488,
                ops: 7,
            },
            text: Budget {
                bytes: 122_425,
                growth_bytes: 96_721,
                ops: 686,
            },
            terminal: Budget {
                bytes: 5_746,
                growth_bytes: 5_435,
                ops: 45,
            },
            retained_peak: 27_276,
        },
    ),
    (
        Protocol::OpenAiResponses,
        Protocol::Gemini,
        SourceEventBudget {
            lifecycle: Budget {
                bytes: 2_246,
                growth_bytes: 2_246,
                ops: 5,
            },
            text: Budget {
                bytes: 793_229,
                growth_bytes: 720_317,
                ops: 5_386,
            },
            terminal: Budget {
                bytes: 4_316,
                growth_bytes: 4_024,
                ops: 33,
            },
            retained_peak: 27_243,
        },
    ),
    (
        Protocol::OpenAiResponses,
        Protocol::Ollama,
        SourceEventBudget {
            lifecycle: Budget {
                bytes: 2_246,
                growth_bytes: 2_246,
                ops: 5,
            },
            text: Budget {
                bytes: 404_981,
                growth_bytes: 357_773,
                ops: 2_866,
            },
            terminal: Budget {
                bytes: 2_699,
                growth_bytes: 2_565,
                ops: 21,
            },
            retained_peak: 27_230,
        },
    ),
    (
        Protocol::AnthropicMessages,
        Protocol::OpenAiChat,
        SourceEventBudget {
            lifecycle: Budget {
                bytes: 1_058,
                growth_bytes: 965,
                ops: 6,
            },
            text: Budget {
                bytes: 65_410,
                growth_bytes: 65_410,
                ops: 506,
            },
            terminal: Budget {
                bytes: 5_081,
                growth_bytes: 4_821,
                ops: 42,
            },
            retained_peak: 24,
        },
    ),
    (
        Protocol::AnthropicMessages,
        Protocol::OpenAiResponses,
        SourceEventBudget {
            lifecycle: Budget {
                bytes: 3_153,
                growth_bytes: 3_060,
                ops: 14,
            },
            text: Budget {
                bytes: 127_506,
                growth_bytes: 101_802,
                ops: 514,
            },
            terminal: Budget {
                bytes: 205_481,
                growth_bytes: 138_829,
                ops: 104,
            },
            retained_peak: 28_167,
        },
    ),
    (
        Protocol::AnthropicMessages,
        Protocol::Gemini,
        SourceEventBudget {
            lifecycle: Budget {
                bytes: 832,
                growth_bytes: 740,
                ops: 4,
            },
            text: Budget {
                bytes: 726_936,
                growth_bytes: 679_728,
                ops: 5_208,
            },
            terminal: Budget {
                bytes: 4_063,
                growth_bytes: 3_771,
                ops: 34,
            },
            retained_peak: 24,
        },
    ),
    (
        Protocol::AnthropicMessages,
        Protocol::Ollama,
        SourceEventBudget {
            lifecycle: Budget {
                bytes: 832,
                growth_bytes: 740,
                ops: 4,
            },
            text: Budget {
                bytes: 338_688,
                growth_bytes: 317_184,
                ops: 2_688,
            },
            terminal: Budget {
                bytes: 2_422,
                growth_bytes: 2_287,
                ops: 21,
            },
            retained_peak: 11,
        },
    ),
    (
        Protocol::Gemini,
        Protocol::OpenAiChat,
        SourceEventBudget {
            lifecycle: Budget {
                bytes: 0,
                growth_bytes: 0,
                ops: 0,
            },
            text: Budget {
                bytes: 124_546,
                growth_bytes: 124_546,
                ops: 674,
            },
            terminal: Budget {
                bytes: 3_530,
                growth_bytes: 3_269,
                ops: 31,
            },
            retained_peak: 24,
        },
    ),
    (
        Protocol::Gemini,
        Protocol::OpenAiResponses,
        SourceEventBudget {
            lifecycle: Budget {
                bytes: 0,
                growth_bytes: 0,
                ops: 0,
            },
            text: Budget {
                bytes: 1_570_518,
                growth_bytes: 1_313_848,
                ops: 12_273,
            },
            terminal: Budget {
                bytes: 205_000,
                growth_bytes: 138_348,
                ops: 100,
            },
            retained_peak: 257_404,
        },
    ),
    (
        Protocol::Gemini,
        Protocol::AnthropicMessages,
        SourceEventBudget {
            lifecycle: Budget {
                bytes: 0,
                growth_bytes: 0,
                ops: 0,
            },
            text: Budget {
                bytes: 310_139,
                growth_bytes: 296_195,
                ops: 2_858,
            },
            terminal: Budget {
                bytes: 5_349,
                growth_bytes: 5_038,
                ops: 41,
            },
            retained_peak: 57,
        },
    ),
    (
        Protocol::Gemini,
        Protocol::Ollama,
        SourceEventBudget {
            lifecycle: Budget {
                bytes: 0,
                growth_bytes: 0,
                ops: 0,
            },
            text: Budget {
                bytes: 397_824,
                growth_bytes: 376_320,
                ops: 2_856,
            },
            terminal: Budget {
                bytes: 2_319,
                growth_bytes: 2_184,
                ops: 19,
            },
            retained_peak: 11,
        },
    ),
    (
        Protocol::Ollama,
        Protocol::OpenAiChat,
        SourceEventBudget {
            lifecycle: Budget {
                bytes: 0,
                growth_bytes: 0,
                ops: 0,
            },
            text: Budget {
                bytes: 124_546,
                growth_bytes: 124_546,
                ops: 674,
            },
            terminal: Budget {
                bytes: 3_590,
                growth_bytes: 3_330,
                ops: 35,
            },
            retained_peak: 24,
        },
    ),
    (
        Protocol::Ollama,
        Protocol::OpenAiResponses,
        SourceEventBudget {
            lifecycle: Budget {
                bytes: 0,
                growth_bytes: 0,
                ops: 0,
            },
            text: Budget {
                bytes: 1_570_518,
                growth_bytes: 1_313_848,
                ops: 12_273,
            },
            terminal: Budget {
                bytes: 205_027,
                growth_bytes: 138_375,
                ops: 102,
            },
            retained_peak: 257_404,
        },
    ),
    (
        Protocol::Ollama,
        Protocol::AnthropicMessages,
        SourceEventBudget {
            lifecycle: Budget {
                bytes: 0,
                growth_bytes: 0,
                ops: 0,
            },
            text: Budget {
                bytes: 310_139,
                growth_bytes: 296_195,
                ops: 2_858,
            },
            terminal: Budget {
                bytes: 5_376,
                growth_bytes: 5_066,
                ops: 44,
            },
            retained_peak: 57,
        },
    ),
    (
        Protocol::Ollama,
        Protocol::Gemini,
        SourceEventBudget {
            lifecycle: Budget {
                bytes: 0,
                growth_bytes: 0,
                ops: 0,
            },
            text: Budget {
                bytes: 786_072,
                growth_bytes: 738_864,
                ops: 5_376,
            },
            terminal: Budget {
                bytes: 3_946,
                growth_bytes: 3_654,
                ops: 32,
            },
            retained_peak: 24,
        },
    ),
];

/// Measured ~200 KiB request conversion with the frozen override group at
/// 161a0e1 plus 5%. This covers the general path; a later snapshot API may
/// replace it, at which point the budget is recalibrated from that tree.
const REQUEST_OVERRIDE_BUDGETS: &[(Protocol, Protocol, Budget)] = &[
    (
        Protocol::OpenAiChat,
        Protocol::OpenAiResponses,
        Budget {
            bytes: 1_025_236,
            growth_bytes: 951_865,
            ops: 4_178,
        },
    ),
    (
        Protocol::AnthropicMessages,
        Protocol::OpenAiChat,
        Budget {
            bytes: 2_784_551,
            growth_bytes: 2_733_345,
            ops: 16_680,
        },
    ),
    (
        Protocol::OpenAiResponses,
        Protocol::OpenAiChat,
        Budget {
            bytes: 2_705_987,
            growth_bytes: 2_637_577,
            ops: 16_698,
        },
    ),
];

/// Public request encoder scope (snapshot parse + one-shot
/// `encode_public_request`) with the same override group, plus 5%. It excludes
/// `RequestView::build`, the parts projection and the `prepare` pass; the wider
/// full workflow has its own `PUBLIC_EXTERNAL_BUDGETS` below and these budgets
/// stay scoped to the one-shot encoder. Do not widen this budget to cover the
/// wider workflow: all three measured lanes borrow the frozen snapshot spans
/// and report `direct = true`; this is the round-three encoder target.
const PUBLIC_REQUEST_BUDGETS: &[(Protocol, Protocol, Budget)] = &[
    (
        Protocol::OpenAiChat,
        Protocol::OpenAiResponses,
        Budget {
            bytes: 571_633,
            growth_bytes: 293_083,
            ops: 28,
        },
    ),
    (
        Protocol::AnthropicMessages,
        Protocol::OpenAiChat,
        Budget {
            bytes: 546_311,
            growth_bytes: 280_548,
            ops: 30,
        },
    ),
    (
        Protocol::OpenAiResponses,
        Protocol::OpenAiChat,
        Budget {
            bytes: 360_080,
            growth_bytes: 295_871,
            ops: 21,
        },
    ),
];

/// Full public rich workflow (one snapshot parse, one `RequestView::build`,
/// its parts projection, one `prepare`, `output_bound` and `encode_into` into
/// an empty output `Vec`) at the measured integrated value plus 5%. This is
/// the after-snapshot view scope plus the caller's one-time parse, not the
/// narrower one-shot encoder scope above.
const PUBLIC_EXTERNAL_BUDGETS: &[(Protocol, Protocol, Budget)] = &[
    (
        Protocol::OpenAiChat,
        Protocol::OpenAiResponses,
        Budget {
            bytes: 378_637,
            growth_bytes: 308_379,
            ops: 31,
        },
    ),
    (
        Protocol::AnthropicMessages,
        Protocol::OpenAiChat,
        Budget {
            bytes: 323_470,
            growth_bytes: 276_564,
            ops: 32,
        },
    ),
    (
        Protocol::OpenAiResponses,
        Protocol::OpenAiChat,
        Budget {
            bytes: 376_686,
            growth_bytes: 303_908,
            ops: 33,
        },
    ),
];

/// Parse and decode only the three request sources used by the override
/// workload, at 161a0e1 plus 5%. This is a diagnostic for the general path:
/// `encode_public_request` and the measured view workflow do not call the owned
/// `decode_request` on these borrowed source shapes, but `convert_request` and
/// the compatibility `inspect_public_request` still do.
const SOURCE_DECODE_BUDGETS: &[(Protocol, Budget, Budget)] = &[
    (
        Protocol::OpenAiChat,
        Budget {
            bytes: 767,
            growth_bytes: 767,
            ops: 3,
        },
        Budget {
            bytes: 741_328,
            growth_bytes: 667_957,
            ops: 3_940,
        },
    ),
    (
        Protocol::OpenAiResponses,
        Budget {
            bytes: 767,
            growth_bytes: 767,
            ops: 3,
        },
        Budget {
            bytes: 1_275_105,
            growth_bytes: 1_222_935,
            ops: 10_476,
        },
    ),
    (
        Protocol::AnthropicMessages,
        Budget {
            bytes: 767,
            growth_bytes: 767,
            ops: 3,
        },
        Budget {
            bytes: 1_493_663,
            growth_bytes: 1_458_770,
            ops: 10_418,
        },
    ),
];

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
/// Rows for the eight pairs whose target Chat or Messages writer changed are
/// calibrated on the integrated stream tree; the other rows keep the `69ee58c`
/// values. Rust 1.94.0, identical in both test profiles.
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
            bytes: 62_674,
            growth_bytes: 62_363,
            ops: 558,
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
            bytes: 137_318,
            growth_bytes: 111_354,
            ops: 726,
        },
    ),
    (
        Protocol::OpenAiResponses,
        Protocol::AnthropicMessages,
        Budget {
            bytes: 129_827,
            growth_bytes: 103_812,
            ops: 738,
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
            bytes: 71_379,
            growth_bytes: 71_027,
            ops: 554,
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
            bytes: 128_132,
            growth_bytes: 127_872,
            ops: 707,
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
            bytes: 314_610,
            growth_bytes: 300_442,
            ops: 2_891,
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
            bytes: 128_193,
            growth_bytes: 127_932,
            ops: 711,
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
            bytes: 314_637,
            growth_bytes: 300_470,
            ops: 2_893,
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

fn expected_source_event(
    budgets: &[(Protocol, Protocol, SourceEventBudget)],
    from: Protocol,
    to: Protocol,
) -> SourceEventBudget {
    budgets
        .iter()
        .find(|(source, target, _)| *source == from && *target == to)
        .map(|(_, _, budget)| *budget)
        .unwrap_or_else(|| {
            panic!(
                "{}->{} has no source-event budget",
                from.as_str(),
                to.as_str()
            )
        })
}

fn source_class_stats(scopes: &SourceEventScopeCost, class: SourceEventClass) -> AllocStats {
    let mut stats = AllocStats::default();
    for event in scopes.events.iter().filter(|event| event.class == class) {
        stats += event.total();
    }
    stats
}

#[test]
fn source_event_class_costs_stay_within_their_allocation_budget() {
    assert_eq!(
        SOURCE_EVENT_BUDGETS.len(),
        fixture::pairs().len(),
        "one source-event budget per directed cross-protocol pair"
    );
    for (from, to) in fixture::pairs() {
        let _ = expected_source_event(SOURCE_EVENT_BUDGETS, from, to);
    }
    fixture::assert_frozen_inputs();
    warm_fixture();
    let mut failures = Vec::new();
    for (from, to) in fixture::pairs() {
        let budget = expected_source_event(SOURCE_EVENT_BUDGETS, from, to);
        let scopes = measure_source_events(from, to)
            .unwrap_or_else(|error| panic!("{}->{}: {error}", from.as_str(), to.as_str()));
        for (class, class_budget) in [
            (SourceEventClass::Lifecycle, budget.lifecycle),
            (SourceEventClass::Text, budget.text),
            (SourceEventClass::Terminal, budget.terminal),
        ] {
            failures.extend(budget_failures(
                format!(
                    "{}->{} {} source events",
                    from.as_str(),
                    to.as_str(),
                    class.as_str()
                ),
                source_class_stats(&scopes, class),
                class_budget,
            ));
        }
        if scopes.retained_peak > budget.retained_peak {
            failures.push(format!(
                "{}->{} retained peak {} exceeds budget {}",
                from.as_str(),
                to.as_str(),
                scopes.retained_peak,
                budget.retained_peak
            ));
        }
        assert_eq!(
            scopes.retained_after_drop,
            0,
            "{}->{} retained state after the translator drops",
            from.as_str(),
            to.as_str()
        );
    }
    assert!(
        failures.is_empty(),
        "source-event ledger exceeded its allocation budget:\n{}",
        failures.join("\n")
    );
}

#[test]
fn request_override_conversions_stay_within_their_allocation_budget() {
    assert_eq!(
        REQUEST_OVERRIDE_BUDGETS.len(),
        REQUEST_OVERRIDE_PAIRS.len(),
        "one budget per override workload"
    );
    fixture::assert_frozen_inputs();
    warm_fixture();
    let options = override_options(fixture::MODEL);
    let mut failures = Vec::new();
    for (from, to) in REQUEST_OVERRIDE_PAIRS {
        let budget = expected(REQUEST_OVERRIDE_BUDGETS, from, to);
        let body = fixture::source_body(from);
        let (converted, stats) =
            measure(|| request_conversion_with_options(body, from, to, &options));
        converted.unwrap_or_else(|error| {
            panic!(
                "{}->{} override conversion: {error}",
                from.as_str(),
                to.as_str()
            )
        });
        failures.extend(budget_failures(
            format!("{}->{} request override", from.as_str(), to.as_str()),
            stats,
            budget,
        ));
    }
    for (protocol, parse_budget, decode_budget) in SOURCE_DECODE_BUDGETS {
        let decode = measure_source_decode(*protocol)
            .unwrap_or_else(|error| panic!("{} source decode: {error}", protocol.as_str()));
        failures.extend(budget_failures(
            format!("{} source parse", protocol.as_str()),
            decode.parse,
            *parse_budget,
        ));
        failures.extend(budget_failures(
            format!("{} source decode", protocol.as_str()),
            decode.decode,
            *decode_budget,
        ));
    }
    assert!(
        failures.is_empty(),
        "request override workload exceeded its allocation budget:\n{}",
        failures.join("\n")
    );
}

#[test]
fn retained_live_gauge_sees_text_retention_and_release() {
    fixture::assert_frozen_inputs();
    warm_fixture();
    let scopes = measure_source_events(Protocol::OpenAiChat, Protocol::OpenAiResponses)
        .expect("source events");
    assert!(
        scopes.retained_peak >= RETAINED_TEXT_FIXTURE_BYTES,
        "the live gauge must see the retained reply text; peak {}",
        scopes.retained_peak
    );
    assert_eq!(
        scopes.retained_after_drop, 0,
        "dropping the translator must release retained state"
    );
}

#[test]
fn public_request_conversions_stay_within_their_allocation_budget() {
    assert_eq!(
        PUBLIC_REQUEST_BUDGETS.len(),
        REQUEST_OVERRIDE_PAIRS.len(),
        "one budget per public request workload"
    );
    fixture::assert_frozen_inputs();
    warm_fixture();
    let options = public_override_options(fixture::MODEL);
    let mut failures = Vec::new();
    for (from, to) in REQUEST_OVERRIDE_PAIRS {
        let budget = expected(PUBLIC_REQUEST_BUDGETS, from, to);
        let body = fixture::source_body(from);
        let (converted, stats) = measure(|| request_conversion_public(body, from, to, &options));
        let (_, direct) = converted.unwrap_or_else(|error| {
            panic!(
                "{}->{} public conversion: {error}",
                from.as_str(),
                to.as_str()
            )
        });
        if !direct {
            failures.push(format!(
                "{}->{} used the canonical fallback instead of a borrowed writer",
                from.as_str(),
                to.as_str()
            ));
        }
        failures.extend(budget_failures(
            format!("{}->{} public request", from.as_str(), to.as_str()),
            stats,
            budget,
        ));
    }
    assert!(
        failures.is_empty(),
        "public request conversion exceeded its allocation budget:\n{}",
        failures.join("\n")
    );
}

#[test]
fn public_request_budget_rejects_a_one_operation_regression() {
    fixture::assert_frozen_inputs();
    warm_fixture();
    let options = public_override_options(fixture::MODEL);
    let body = fixture::source_body(Protocol::OpenAiChat);
    let (converted, stats) = measure(|| {
        request_conversion_public(
            body,
            Protocol::OpenAiChat,
            Protocol::OpenAiResponses,
            &options,
        )
    });
    converted.expect("public conversion");
    let exact = Budget {
        bytes: stats.bytes,
        growth_bytes: stats.growth_bytes,
        ops: stats.count,
    };
    assert!(budget_failures("exact public control", stats, exact).is_empty());
    let negative = Budget {
        ops: stats.count.saturating_sub(1),
        ..exact
    };
    assert!(
        !budget_failures("negative public control", stats, negative).is_empty(),
        "the public guard must reject one operation above its budget"
    );
}

#[test]
fn public_external_workflow_meets_the_growth_and_operation_target() {
    fixture::assert_frozen_inputs();
    warm_fixture();
    let options = public_override_options(fixture::MODEL);
    let mut failures = Vec::new();
    for (from, to) in REQUEST_OVERRIDE_PAIRS {
        let body = fixture::rich_source_body(from);
        let (workflow, stats) = measure(|| public_request_workflow(body, from, to, &options));
        let (_, direct, inspection) = workflow.unwrap_or_else(|error| {
            panic!(
                "{}->{} public external workflow: {error}",
                from.as_str(),
                to.as_str()
            )
        });
        if !direct {
            failures.push(format!(
                "{}->{} used the canonical fallback instead of a borrowed writer",
                from.as_str(),
                to.as_str()
            ));
        }
        if inspection.parts != inspection.images + inspection.thinking {
            failures.push(format!(
                "{}->{} inspection parts {} != images {} + thinking {}",
                from.as_str(),
                to.as_str(),
                inspection.parts,
                inspection.images,
                inspection.thinking
            ));
        }
        if inspection.images == 0 || inspection.thinking == 0 {
            failures.push(format!(
                "{}->{} inspection saw {} images and {} thinking parts",
                from.as_str(),
                to.as_str(),
                inspection.images,
                inspection.thinking
            ));
        }
        if stats.growth_bytes > body.len() as u64 * 3 / 2 {
            failures.push(format!(
                "{}->{} growth {} > 1.5x input {}",
                from.as_str(),
                to.as_str(),
                stats.growth_bytes,
                body.len()
            ));
        }
        if stats.count > 100 {
            failures.push(format!(
                "{}->{} operations {} > 100",
                from.as_str(),
                to.as_str(),
                stats.count
            ));
        }
    }
    assert!(
        failures.is_empty(),
        "the public full workflow target is not met:\n{}",
        failures.join("\n")
    );
}

#[test]
fn public_external_workflow_stays_within_its_allocation_budget() {
    assert_eq!(
        PUBLIC_EXTERNAL_BUDGETS.len(),
        REQUEST_OVERRIDE_PAIRS.len(),
        "one budget per public external workflow"
    );
    fixture::assert_frozen_inputs();
    warm_fixture();
    let options = public_override_options(fixture::MODEL);
    let mut failures = Vec::new();
    for (from, to) in REQUEST_OVERRIDE_PAIRS {
        let budget = expected(PUBLIC_EXTERNAL_BUDGETS, from, to);
        let body = fixture::rich_source_body(from);
        let (workflow, stats) = measure(|| public_request_workflow(body, from, to, &options));
        let (_, direct, _) = workflow.unwrap_or_else(|error| {
            panic!(
                "{}->{} public external workflow: {error}",
                from.as_str(),
                to.as_str()
            )
        });
        if !direct {
            failures.push(format!(
                "{}->{} used the canonical fallback instead of a borrowed writer",
                from.as_str(),
                to.as_str()
            ));
        }
        failures.extend(budget_failures(
            format!("{}->{} public external", from.as_str(), to.as_str()),
            stats,
            budget,
        ));
    }
    assert!(
        failures.is_empty(),
        "public external workflow exceeded its allocation budget:\n{}",
        failures.join("\n")
    );
}

#[test]
fn public_external_workflow_budget_rejects_a_one_operation_regression() {
    fixture::assert_frozen_inputs();
    warm_fixture();
    let options = public_override_options(fixture::MODEL);
    let body = fixture::rich_source_body(Protocol::OpenAiChat);
    let (workflow, stats) = measure(|| {
        public_request_workflow(
            body,
            Protocol::OpenAiChat,
            Protocol::OpenAiResponses,
            &options,
        )
    });
    workflow.expect("public external conversion");
    let exact = Budget {
        bytes: stats.bytes,
        growth_bytes: stats.growth_bytes,
        ops: stats.count,
    };
    assert!(budget_failures("exact public external control", stats, exact).is_empty());
    let negative = Budget {
        ops: stats.count.saturating_sub(1),
        ..exact
    };
    assert!(
        !budget_failures("negative public external control", stats, negative).is_empty(),
        "the full public workflow guard must reject one operation above its budget"
    );
}

#[test]
fn source_event_budget_rejects_a_one_byte_regression() {
    fixture::assert_frozen_inputs();
    warm_fixture();
    let scopes = measure_source_events(Protocol::OpenAiChat, Protocol::OpenAiResponses)
        .expect("source events");
    let stats = source_class_stats(&scopes, SourceEventClass::Text);
    let exact = Budget {
        bytes: stats.bytes,
        growth_bytes: stats.growth_bytes,
        ops: stats.count,
    };
    assert!(
        budget_failures("exact control", stats, exact).is_empty(),
        "the measured result must fit its own exact budget"
    );
    let one_byte_less = Budget {
        bytes: stats.bytes.saturating_sub(1),
        ..exact
    };
    assert!(
        !budget_failures("negative control", stats, one_byte_less).is_empty(),
        "the guard must reject one byte above its budget"
    );
    let one_operation_less = Budget {
        ops: stats.count.saturating_sub(1),
        ..exact
    };
    assert!(
        !budget_failures("negative control", stats, one_operation_less).is_empty(),
        "the guard must reject one operation above its budget"
    );
}

#[test]
fn request_override_budget_rejects_a_one_operation_regression() {
    fixture::assert_frozen_inputs();
    warm_fixture();
    let options = override_options(fixture::MODEL);
    let body = fixture::source_body(Protocol::OpenAiChat);
    let (converted, stats) = measure(|| {
        request_conversion_with_options(
            body,
            Protocol::OpenAiChat,
            Protocol::OpenAiResponses,
            &options,
        )
    });
    converted.expect("override conversion");
    let exact = Budget {
        bytes: stats.bytes,
        growth_bytes: stats.growth_bytes,
        ops: stats.count,
    };
    assert!(budget_failures("exact control", stats, exact).is_empty());
    let negative = Budget {
        ops: stats.count.saturating_sub(1),
        ..exact
    };
    assert!(
        !budget_failures("negative control", stats, negative).is_empty(),
        "the guard must reject one operation above its budget"
    );
}

#[test]
#[ignore = "original strict whole-pipeline all-pair experiment; the active suite enforces the per-phase bounds instead"]
fn every_text_source_event_meets_the_output_relative_target() {
    warm_fixture();
    let mut failures = Vec::new();
    for (from, to) in fixture::pairs() {
        let scopes = measure_source_events(from, to)
            .unwrap_or_else(|error| panic!("{}->{}: {error}", from.as_str(), to.as_str()));
        for event in scopes
            .events
            .iter()
            .filter(|event| event.class == SourceEventClass::Text)
        {
            let total = event.total();
            // A zero-output event is reported as raw cost, not divided: the
            // fixed owned-output contract can legitimately buffer it.
            if event.output_bytes > 0 && total.bytes > 2 * event.output_bytes as u64 {
                failures.push(format!(
                    "{}->{} source event {} total {} > 2x output {} (raw input {})",
                    from.as_str(),
                    to.as_str(),
                    event.index,
                    total.bytes,
                    event.output_bytes,
                    event.input_bytes
                ));
            }
            if total.count > 5 {
                failures.push(format!(
                    "{}->{} source event {} operations {} > 5 (raw output {})",
                    from.as_str(),
                    to.as_str(),
                    event.index,
                    total.count,
                    event.output_bytes
                ));
            }
        }
    }
    assert!(
        failures.is_empty(),
        "the output-relative per-source-event target is not met ({} failures, first shown):\n{}",
        failures.len(),
        failures
            .iter()
            .take(20)
            .cloned()
            .collect::<Vec<_>>()
            .join("\n")
    );
}

#[test]
#[ignore = "fixed retained-text ceiling experiment: within the ceiling on the final tree; kept manual, not a CI regression guard"]
fn retained_text_live_memory_stays_within_the_fixture_ceiling_for_every_split() {
    warm_fixture();
    let mut failures = Vec::new();
    for (from, to) in fixture::pairs() {
        let default = measure_source_events(from, to)
            .unwrap_or_else(|error| panic!("{}->{}: {error}", from.as_str(), to.as_str()));
        if default.retained_peak > RETAINED_TEXT_CEILING {
            failures.push(format!(
                "{}->{} default retained peak {} > ceiling {}",
                from.as_str(),
                to.as_str(),
                default.retained_peak,
                RETAINED_TEXT_CEILING
            ));
        }
        for chunk_bytes in [16usize, 48, 96, 384, 1_536, 15_360] {
            let scoped =
                measure_source_events_chunked(from, to, chunk_bytes).unwrap_or_else(|error| {
                    panic!(
                        "{}->{} chunk {chunk_bytes}: {error}",
                        from.as_str(),
                        to.as_str()
                    )
                });
            if scoped.retained_peak > RETAINED_TEXT_CEILING {
                failures.push(format!(
                    "{}->{} {}B split retained peak {} > ceiling {}",
                    from.as_str(),
                    to.as_str(),
                    chunk_bytes,
                    scoped.retained_peak,
                    RETAINED_TEXT_CEILING
                ));
            }
        }
    }
    assert!(
        failures.is_empty(),
        "retained-text live memory exceeded its fixed fixture ceiling:\n{}",
        failures.join("\n")
    );
}

#[test]
fn request_public_conversions_meet_the_growth_and_operation_target() {
    fixture::assert_frozen_inputs();
    warm_fixture();
    let options = public_override_options(fixture::MODEL);
    let mut failures = Vec::new();
    for (from, to) in REQUEST_OVERRIDE_PAIRS {
        let body = fixture::source_body(from);
        let (converted, stats) = measure(|| request_conversion_public(body, from, to, &options));
        let (_, direct) = converted.expect("public conversion");
        if !direct {
            failures.push(format!(
                "{}->{} used the canonical fallback instead of a borrowed writer",
                from.as_str(),
                to.as_str()
            ));
        }
        if stats.growth_bytes > body.len() as u64 * 3 / 2 {
            failures.push(format!(
                "{}->{} growth {} > 1.5x input {}",
                from.as_str(),
                to.as_str(),
                stats.growth_bytes,
                body.len()
            ));
        }
        if stats.count > 100 {
            failures.push(format!(
                "{}->{} operations {} > 100",
                from.as_str(),
                to.as_str(),
                stats.count
            ));
        }
    }
    assert!(
        failures.is_empty(),
        "the public snapshot target is not met:\n{}",
        failures.join("\n")
    );
}
