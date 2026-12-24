// SPDX-License-Identifier: Apache-2.0
//! Broken input for the tests of every reader.

/// Feed `check` every truncation of `body`, then random edits of it. The second
/// argument is the number of bytes cut off, and zero for an edited body. The
/// seed is fixed, so a failure repeats.
pub(crate) fn every(body: &[u8], mut check: impl FnMut(&[u8], usize)) {
    const NOISE: &[u8] = b"{}[]\",:;=\\-\r\n0e.u";
    for end in 0..body.len() {
        check(&body[..end], body.len() - end);
    }
    let mut state: u64 = 0x2545_f491_4f6c_dd1d;
    let mut below = move |limit: usize| {
        state ^= state << 13;
        state ^= state >> 7;
        state ^= state << 17;
        (state % limit.max(1) as u64) as usize
    };
    for _ in 0..4000 {
        let mut copy = body.to_vec();
        for _ in 0..=below(4) {
            let at = below(copy.len());
            match below(5) {
                0 => copy[at] = below(256) as u8,
                1 => copy[at] = NOISE[below(NOISE.len())],
                2 => copy.insert(at, NOISE[below(NOISE.len())]),
                3 => {
                    copy.remove(at);
                }
                _ => {
                    let end = (at + below(16)).min(copy.len());
                    let piece = copy[at..end].to_vec();
                    let to = below(copy.len());
                    copy.splice(to..to, piece);
                }
            }
        }
        check(&copy, 0);
    }
}
