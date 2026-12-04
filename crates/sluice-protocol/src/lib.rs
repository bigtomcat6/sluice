//! Placeholder for the shared Rust protocol crate.
//!
//! The language-neutral conformance corpus in `testdata/conformance` is the
//! source of truth for wire behavior. This crate intentionally has no
//! dependencies yet; shared decoding and fixture helpers will land here before
//! the GUI's native boundary starts using them.

#![forbid(unsafe_code)]

/// The conformance fixture format this crate targets.
pub const CONFORMANCE_FORMAT: u32 = 1;

#[cfg(test)]
mod tests {
    use super::CONFORMANCE_FORMAT;

    #[test]
    fn targets_the_documented_fixture_format() {
        assert_eq!(CONFORMANCE_FORMAT, 1);
    }
}

// M1 rehearsal: path-aware verification Rust lane.
