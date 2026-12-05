// SPDX-License-Identifier: Apache-2.0
//! Deterministic weighted sampling without replacement.

/// Return every index in `weights` once, ordered by the Efraimidis–Spirakis
/// weighted-random key `-ln(u) / weight` (smaller wins).
///
/// Draws happen in input order from a SplitMix64 stream seeded with `seed`, so
/// the same inputs always produce the same permutation. Sorting is stable, so
/// equal scores keep pool order.
pub fn weighted_order_without_replacement(weights: &[f64], seed: u64) -> Vec<usize> {
    let mut rng = SplitMix64::new(seed);
    let mut keyed: Vec<(f64, usize)> = weights
        .iter()
        .enumerate()
        .map(|(index, weight)| {
            let u = rng.next_f64().max(1e-12);
            let score = -u.ln() / weight.max(1e-9);
            (score, index)
        })
        .collect();
    keyed.sort_by(|a, b| a.0.partial_cmp(&b.0).unwrap_or(std::cmp::Ordering::Equal));
    keyed.into_iter().map(|(_, index)| index).collect()
}

struct SplitMix64 {
    state: u64,
}

impl SplitMix64 {
    fn new(seed: u64) -> Self {
        Self {
            state: seed.wrapping_add(0x9e3779b97f4a7c15),
        }
    }

    fn next_u64(&mut self) -> u64 {
        self.state = self.state.wrapping_add(0x9e3779b97f4a7c15);
        let mut z = self.state;
        z = (z ^ (z >> 30)).wrapping_mul(0xbf58476d1ce4e5b9);
        z = (z ^ (z >> 27)).wrapping_mul(0x94d049bb133111eb);
        z ^ (z >> 31)
    }

    fn next_f64(&mut self) -> f64 {
        (self.next_u64() >> 11) as f64 / (1u64 << 53) as f64
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn empty_input_produces_an_empty_order() {
        assert!(weighted_order_without_replacement(&[], 7).is_empty());
    }

    #[test]
    fn every_index_appears_exactly_once() {
        let order = weighted_order_without_replacement(&[1.0, 3.0, 2.0, 0.5], 42);
        let mut seen = order.clone();
        seen.sort_unstable();
        assert_eq!(seen, vec![0, 1, 2, 3]);
    }

    #[test]
    fn a_fixed_seed_pins_the_draw_order() {
        assert_eq!(
            weighted_order_without_replacement(&[1.0, 3.0, 2.0], 42),
            vec![1, 2, 0]
        );
        assert_eq!(
            weighted_order_without_replacement(&[1.0, 3.0, 2.0], 42),
            vec![1, 2, 0]
        );
    }

    #[test]
    fn zero_negative_and_nan_weights_stay_reachable() {
        let order = weighted_order_without_replacement(&[0.0, -1.0, f64::NAN], 9);
        let mut seen = order.clone();
        seen.sort_unstable();
        assert_eq!(seen, vec![0, 1, 2]);
    }
}
