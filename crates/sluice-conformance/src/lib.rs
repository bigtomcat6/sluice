//! Shared Rust replay for the language-neutral conformance corpus.
//!
//! The crate is a non-published test harness. It owns one strict inventory for
//! format 1 and format 2, the two language skip manifests, the exact fixture-ID
//! decision setup, the decision replay that calls the pure `sluice-decision`
//! codecs, and the conversation replay that calls the pure `sluice-protocol`
//! conversions.

#![forbid(unsafe_code)]

pub mod conversation;
pub mod fixture;
pub mod inventory;
pub mod json;
pub mod replay;
pub mod runner;
pub mod setup;

/// The normal executable fixture version. Decision responses and preflight
/// errors use the scoped format 2 documented beside it.
pub const CONFORMANCE_FORMAT: u32 = 1;

/// The scoped decision assertion format.
pub const CONFORMANCE_FORMAT_DECISION: u32 = 2;
