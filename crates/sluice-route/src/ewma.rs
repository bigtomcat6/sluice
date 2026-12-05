// SPDX-License-Identifier: Apache-2.0
//! Lock-free exponential moving averages over atomic `f64` bits.

use std::sync::atomic::{AtomicU64, Ordering};

/// Blend one sample into `atom` with `alpha`.
///
/// `seed_empty` treats a current value of exactly zero as "no history yet" and
/// stores the sample directly. The compare-exchange loop makes concurrent
/// updates lossless: every accepted sample sees the then-current value.
pub fn update(atom: &AtomicU64, sample: f64, alpha: f64, seed_empty: bool) {
    let mut current = atom.load(Ordering::SeqCst);
    loop {
        let previous = f64::from_bits(current);
        let next = if seed_empty && previous == 0.0 {
            sample
        } else {
            previous + alpha * (sample - previous)
        };
        match atom.compare_exchange_weak(
            current,
            next.to_bits(),
            Ordering::SeqCst,
            Ordering::SeqCst,
        ) {
            Ok(_) => return,
            Err(observed) => current = observed,
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn atom(value: f64) -> AtomicU64 {
        AtomicU64::new(value.to_bits())
    }

    #[test]
    fn seeds_an_empty_average_with_the_first_sample() {
        let value = atom(0.0);
        update(&value, 40.0, 0.2, true);
        assert_eq!(f64::from_bits(value.load(Ordering::SeqCst)), 40.0);
    }

    #[test]
    fn blends_existing_values_by_alpha() {
        let value = atom(1.0);
        update(&value, 0.0, 0.2, true);
        assert!((f64::from_bits(value.load(Ordering::SeqCst)) - 0.8).abs() < 1e-12);
    }

    #[test]
    fn without_seeding_zero_is_a_real_value() {
        let value = atom(0.0);
        update(&value, 10.0, 0.5, false);
        assert!((f64::from_bits(value.load(Ordering::SeqCst)) - 5.0).abs() < 1e-12);
    }
}
