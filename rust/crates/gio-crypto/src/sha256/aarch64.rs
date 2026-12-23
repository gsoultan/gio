//! SHA-256 with the ARMv8 cryptography extensions.

use core::arch::aarch64::*;
use std::arch::is_aarch64_feature_detected;

use super::{ROUND, State};
use crate::block::BLOCK;

/// Compresses the blocks, or returns false if the processor cannot.
#[inline]
pub(super) fn compress(state: &mut State, blocks: &[[u8; BLOCK]]) -> bool {
    if !is_aarch64_feature_detected!("sha2") {
        return false;
    }
    // SAFETY: the processor has the SHA-2 instructions, and every AArch64
    // processor gio runs on has NEON, which they imply.
    #[allow(unsafe_code)]
    unsafe {
        sha2(state, blocks);
    }
    true
}

/// Four words, the first in the lowest lane.
#[inline]
#[target_feature(enable = "neon")]
fn lanes([a, b, c, d]: [u32; 4]) -> uint32x4_t {
    let pair = |low: u32, high: u32| u64::from(high) << 32 | u64::from(low);
    vreinterpretq_u32_u64(vcombine_u64(vcreate_u64(pair(a, b)), vcreate_u64(pair(c, d))))
}

/// Four big-endian words of a block.
#[inline]
#[target_feature(enable = "neon")]
fn load(bytes: &[u8; 16]) -> uint32x4_t {
    let value = u128::from_le_bytes(*bytes);
    let raw = vcombine_u8(vcreate_u8(value as u64), vcreate_u8((value >> 64) as u64));
    vreinterpretq_u32_u8(vrev32q_u8(raw))
}

#[target_feature(enable = "neon,sha2")]
fn sha2(state: &mut State, blocks: &[[u8; BLOCK]]) {
    let [a, b, c, d, e, f, g, h] = *state;
    let mut abcd = lanes([a, b, c, d]);
    let mut efgh = lanes([e, f, g, h]);
    for block in blocks {
        let (start_abcd, start_efgh) = (abcd, efgh);
        let [mut w0, mut w1, mut w2, mut w3] = [vdupq_n_u32(0); 4];
        for (word, bytes) in [&mut w0, &mut w1, &mut w2, &mut w3].into_iter().zip(block.as_chunks().0) {
            *word = load(bytes);
        }
        for constants in ROUND.as_chunks::<4>().0 {
            let sum = vaddq_u32(w0, lanes(*constants));
            let before = abcd;
            abcd = vsha256hq_u32(abcd, efgh, sum);
            efgh = vsha256h2q_u32(efgh, before, sum);
            // The four words after w3. The last four times nothing uses them.
            (w0, w1, w2, w3) = (w1, w2, w3, vsha256su1q_u32(vsha256su0q_u32(w0, w1), w2, w3));
        }
        abcd = vaddq_u32(abcd, start_abcd);
        efgh = vaddq_u32(efgh, start_efgh);
    }
    *state = [
        vgetq_lane_u32::<0>(abcd),
        vgetq_lane_u32::<1>(abcd),
        vgetq_lane_u32::<2>(abcd),
        vgetq_lane_u32::<3>(abcd),
        vgetq_lane_u32::<0>(efgh),
        vgetq_lane_u32::<1>(efgh),
        vgetq_lane_u32::<2>(efgh),
        vgetq_lane_u32::<3>(efgh),
    ];
}
