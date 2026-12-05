// SPDX-License-Identifier: Apache-2.0
//! Generic rendezvous hashing.
//!
//! A key is hashed into the same `u64` affinity space as before, so removing a
//! route moves only the affinities it owned.

use sha2::{Digest, Sha256};

/// FNV-1a 64-bit hash. Used for affinity partitioning; security is not
/// required, determinism is.
pub fn hash64(bytes: &[u8]) -> u64 {
    let mut h = 0xcbf29ce484222325u64;
    for &byte in bytes {
        h ^= u64::from(byte);
        h = h.wrapping_mul(0x100000001b3);
    }
    h
}

/// Route identity material fed into rendezvous scoring.
///
/// Implementations must write the exact same bytes they want hashed; the
/// caller controls the framing and ordering.
pub trait Key {
    fn hash_into(&self, update: &mut dyn FnMut(&[u8]));
}

/// Score one key for one affinity. Higher wins.
pub fn score<K: Key + ?Sized>(affinity: u64, key: &K) -> u64 {
    let mut hash = Sha256::new();
    hash.update(affinity.to_le_bytes());
    key.hash_into(&mut |bytes| {
        hash.update(bytes);
    });
    let digest = hash.finalize();
    u64::from_le_bytes(digest[..8].try_into().expect("SHA-256 has 32 bytes"))
}

/// Rendezvous home over `pool`. Returns the index of the key with the highest
/// score; ties break in pool order. Rendezvous hashing moves only the keys
/// owned by a removed key, never the rest.
pub fn home<K: Key + ?Sized>(affinity: u64, pool: &[&K]) -> usize {
    debug_assert!(!pool.is_empty());
    let mut best_index = 0;
    let mut best_score = score(affinity, pool[0]);
    for (index, key) in pool.iter().enumerate().skip(1) {
        let candidate = score(affinity, *key);
        if candidate > best_score {
            best_score = candidate;
            best_index = index;
        }
    }
    best_index
}

#[cfg(test)]
mod tests {
    use super::*;

    struct TestKey {
        model: &'static str,
        id: &'static str,
    }

    impl Key for TestKey {
        fn hash_into(&self, update: &mut dyn FnMut(&[u8])) {
            update(&(self.model.len() as u64).to_le_bytes());
            update(self.model.as_bytes());
            update(self.id.as_bytes());
        }
    }

    fn key(id: &'static str) -> TestKey {
        TestKey { model: "m", id }
    }

    #[test]
    fn scoring_pins_the_key_framing() {
        // SHA-256(42u64_le || 1u64_le || "m" || "a"), first 8 bytes LE.
        assert_eq!(
            score(42, &key("a")),
            9_214_684_980_209_761_101,
            "rendezvous key bytes must stay model-length-prefixed"
        );
    }

    #[test]
    fn rendezvous_is_stable_for_the_same_key() {
        let keys = ["a", "b", "c"].map(key);
        let pool: Vec<_> = keys.iter().collect();
        let first = home(hash64(b"affinity"), &pool);
        let second = home(hash64(b"affinity"), &pool);
        assert_eq!(first, second);
    }

    #[test]
    fn removing_a_key_moves_only_its_own_affinities() {
        let keys = ["a", "b", "c", "d", "e"].map(key);
        let pool: Vec<_> = keys.iter().collect();
        let reduced: Vec<&TestKey> = pool.iter().copied().filter(|key| key.id != "c").collect();

        let mut moved = 0;
        let mut moved_off_removed = 0;
        for affinity in 0..1_000u64 {
            let before = pool[home(affinity, &pool)].id;
            let after = reduced[home(affinity, &reduced)].id;
            if before != after {
                moved += 1;
                if before != "c" {
                    moved_off_removed += 1;
                }
            }
        }
        assert!(moved > 150, "removed key owned too few affinities: {moved}");
        assert!(moved < 250, "too many affinities moved: {moved}");
        assert_eq!(
            moved_off_removed, 0,
            "affinities not owned by the removed key must not move"
        );
    }
}
