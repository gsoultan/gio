//! SHA-256 (FIPS 180-4), on the processor's own instructions where it has them.

use crate::block::{BLOCK, Blocks};
use crate::wipe;

#[cfg(target_arch = "aarch64")]
mod aarch64;
mod portable;
#[cfg(target_arch = "x86_64")]
mod x86_64;

type State = [u32; 8];

/// The fractional parts of the square roots of the first eight primes.
const START: State =
    [0x6a09e667, 0xbb67ae85, 0x3c6ef372, 0xa54ff53a, 0x510e527f, 0x9b05688c, 0x1f83d9ab, 0x5be0cd19];

/// The fractional parts of the cube roots of the first 64 primes.
#[rustfmt::skip]
const ROUND: [u32; 64] = [
    0x428a2f98, 0x71374491, 0xb5c0fbcf, 0xe9b5dba5, 0x3956c25b, 0x59f111f1, 0x923f82a4, 0xab1c5ed5,
    0xd807aa98, 0x12835b01, 0x243185be, 0x550c7dc3, 0x72be5d74, 0x80deb1fe, 0x9bdc06a7, 0xc19bf174,
    0xe49b69c1, 0xefbe4786, 0x0fc19dc6, 0x240ca1cc, 0x2de92c6f, 0x4a7484aa, 0x5cb0a9dc, 0x76f988da,
    0x983e5152, 0xa831c66d, 0xb00327c8, 0xbf597fc7, 0xc6e00bf3, 0xd5a79147, 0x06ca6351, 0x14292967,
    0x27b70a85, 0x2e1b2138, 0x4d2c6dfc, 0x53380d13, 0x650a7354, 0x766a0abb, 0x81c2c92e, 0x92722c85,
    0xa2bfe8a1, 0xa81a664b, 0xc24b8b70, 0xc76c51a3, 0xd192e819, 0xd6990624, 0xf40e3585, 0x106aa070,
    0x19a4c116, 0x1e376c08, 0x2748774c, 0x34b0bcb5, 0x391c0cb3, 0x4ed8aa4a, 0x5b9cca4f, 0x682e6ff3,
    0x748f82ee, 0x78a5636f, 0x84c87814, 0x8cc70208, 0x90befffa, 0xa4506ceb, 0xbef9a3f7, 0xc67178f2,
];

/// A SHA-256 in progress.
#[derive(Clone)]
pub struct Sha256 {
    state: State,
    blocks: Blocks,
}

impl Sha256 {
    /// Starts a hash.
    #[must_use]
    pub const fn new() -> Self {
        Self { state: START, blocks: Blocks::new() }
    }

    /// The hash of `data`.
    #[must_use]
    pub fn digest(data: &[u8]) -> [u8; 32] {
        let mut hash = Self::new();
        hash.update(data);
        hash.finish()
    }

    /// Adds the next piece of data.
    pub fn update(&mut self, data: &[u8]) {
        self.blocks.update(data, |blocks| compress(&mut self.state, blocks));
    }

    /// The hash of everything added so far.
    #[must_use]
    pub fn finish(&self) -> [u8; 32] {
        let mut state = self.state;
        self.blocks.finish(u64::to_be_bytes, |blocks| compress(&mut state, blocks));
        let mut out = [0; 32];
        for (to, word) in out.as_chunks_mut().0.iter_mut().zip(state) {
            *to = word.to_be_bytes();
        }
        out
    }

    /// Overwrites the state, for hashes of secrets.
    pub(crate) fn wipe(&mut self) {
        wipe(&mut self.state);
        self.blocks.wipe();
    }
}

impl Default for Sha256 {
    fn default() -> Self {
        Self::new()
    }
}

/// Runs the blocks through the state on the fastest path there is.
fn compress(state: &mut State, blocks: &[[u8; BLOCK]]) {
    #[cfg(target_arch = "x86_64")]
    if x86_64::compress(state, blocks) {
        return;
    }
    #[cfg(target_arch = "aarch64")]
    if aarch64::compress(state, blocks) {
        return;
    }
    portable::compress(state, blocks);
}

/// The name of the path this processor uses, for benchmarks.
#[must_use]
pub fn path() -> &'static str {
    #[cfg(target_arch = "x86_64")]
    if x86_64::compress(&mut START.clone(), &[]) {
        return "SHA-NI";
    }
    #[cfg(target_arch = "aarch64")]
    if aarch64::compress(&mut START.clone(), &[]) {
        return "ARMv8 SHA-2";
    }
    "portable"
}

#[cfg(test)]
mod tests {
    use super::*;

    /// Every path gives what the plain one does, for one block and for more.
    #[test]
    fn paths_agree() {
        let mut state = START;
        let mut data = [[0u8; BLOCK]; 5];
        for round in 0..if cfg!(miri) { 12 } else { 200u32 } {
            for (i, byte) in data.as_flattened_mut().iter_mut().enumerate() {
                *byte = byte.wrapping_mul(31).wrapping_add((i as u32 ^ round) as u8);
            }
            let blocks = &data[..round as usize % 6];
            let (mut fast, mut plain) = (state, state);
            compress(&mut fast, blocks);
            portable::compress(&mut plain, blocks);
            assert_eq!(fast, plain, "round {round}");
            state = plain;
        }
    }
}
