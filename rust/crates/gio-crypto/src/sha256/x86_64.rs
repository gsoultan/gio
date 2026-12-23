//! SHA-256 with the x86 SHA extensions.

use core::arch::x86_64::*;
use std::is_x86_feature_detected;

use super::{ROUND, State};
use crate::block::BLOCK;

/// Compresses the blocks, or returns false if the processor cannot.
#[inline]
pub(super) fn compress(state: &mut State, blocks: &[[u8; BLOCK]]) -> bool {
    if !(is_x86_feature_detected!("sha") && is_x86_feature_detected!("sse4.1")) {
        return false;
    }
    // SAFETY: the processor has the SHA extensions and SSE4.1, which implies
    // SSSE3 and SSE2.
    #[allow(unsafe_code)]
    unsafe {
        sha_ni(state, blocks);
    }
    true
}

/// Four words, the first in the lowest lane.
#[inline]
#[target_feature(enable = "sse2")]
fn lanes([a, b, c, d]: [u32; 4]) -> __m128i {
    _mm_set_epi32(d as i32, c as i32, b as i32, a as i32)
}

/// Four big-endian words of a block.
#[inline]
#[target_feature(enable = "sse2,ssse3")]
fn load(bytes: &[u8; 16]) -> __m128i {
    let value = u128::from_le_bytes(*bytes);
    let raw = _mm_set_epi64x((value >> 64) as i64, value as i64);
    _mm_shuffle_epi8(raw, _mm_set_epi64x(0x0c0d0e0f_08090a0b, 0x04050607_00010203))
}

#[target_feature(enable = "sha,sse2,ssse3,sse4.1")]
fn sha_ni(state: &mut State, blocks: &[[u8; BLOCK]]) {
    let [a, b, c, d, e, f, g, h] = *state;
    // The instructions want the words in this order.
    let mut abef = lanes([f, e, b, a]);
    let mut cdgh = lanes([h, g, d, c]);
    for block in blocks {
        let (start_abef, start_cdgh) = (abef, cdgh);
        let [mut w0, mut w1, mut w2, mut w3] = [_mm_setzero_si128(); 4];
        for (word, bytes) in [&mut w0, &mut w1, &mut w2, &mut w3].into_iter().zip(block.as_chunks().0) {
            *word = load(bytes);
        }
        for constants in ROUND.as_chunks::<4>().0 {
            let sum = _mm_add_epi32(w0, lanes(*constants));
            cdgh = _mm_sha256rnds2_epu32(cdgh, abef, sum);
            abef = _mm_sha256rnds2_epu32(abef, cdgh, _mm_shuffle_epi32::<0x0e>(sum));
            // The four words after w3. The last four times nothing uses them.
            let next = _mm_add_epi32(_mm_sha256msg1_epu32(w0, w1), _mm_alignr_epi8::<4>(w3, w2));
            (w0, w1, w2, w3) = (w1, w2, w3, _mm_sha256msg2_epu32(next, w3));
        }
        abef = _mm_add_epi32(abef, start_abef);
        cdgh = _mm_add_epi32(cdgh, start_cdgh);
    }
    *state = [
        _mm_extract_epi32::<3>(abef) as u32,
        _mm_extract_epi32::<2>(abef) as u32,
        _mm_extract_epi32::<3>(cdgh) as u32,
        _mm_extract_epi32::<2>(cdgh) as u32,
        _mm_extract_epi32::<1>(abef) as u32,
        _mm_extract_epi32::<0>(abef) as u32,
        _mm_extract_epi32::<1>(cdgh) as u32,
        _mm_extract_epi32::<0>(cdgh) as u32,
    ];
}
