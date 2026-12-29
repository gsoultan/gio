//! Versions for x86-64: `GF2P8AFFINEQB` where the processor has it, which
//! multiplies in one instruction, and otherwise `PSHUFB`, which looks up the
//! products of both halves of a byte.

use std::arch::x86_64::*;

use super::{Pass, WIDTH};
use crate::field::Factor;

pub fn versions() -> [Option<(&'static str, Pass)>; 3] {
    let avx2 = is_x86_feature_detected!("avx2");
    let gfni = is_x86_feature_detected!("gfni");
    let avx512 = is_x86_feature_detected!("avx512f");
    [
        (gfni && avx512).then_some(("GFNI and AVX-512", gfni_512_pass as Pass)),
        (gfni && avx2).then_some(("GFNI and AVX2", gfni_256_pass as Pass)),
        avx2.then_some(("AVX2", avx2_pass as Pass)),
    ]
}

/// The start of every vector of `N` bytes that fits in `out`. Sources shorter
/// than `out`, which the caller rules out, end it sooner.
fn starts<const N: usize>(sources: &[&[u8]; WIDTH], out: &[u8]) -> std::iter::StepBy<std::ops::Range<usize>> {
    let len = sources.iter().fold(out.len(), |len, source| len.min(source.len()));
    let len = len & !(N.wrapping_sub(1));
    (0..len).step_by(N)
}

fn done<const N: usize>(sources: &[&[u8]; WIDTH], out: &[u8]) -> usize {
    starts::<N>(sources, out).len().wrapping_mul(N)
}

fn gfni_512_pass(factors: &[&Factor; WIDTH], sources: &[&[u8]; WIDTH], out: &mut [u8], add: bool) -> usize {
    // SAFETY: `versions` offers this only to processors that have the features.
    unsafe { gfni_512(factors, sources, out, add) }
    done::<64>(sources, out)
}

fn gfni_256_pass(factors: &[&Factor; WIDTH], sources: &[&[u8]; WIDTH], out: &mut [u8], add: bool) -> usize {
    // SAFETY: as in `gfni_512_pass`.
    unsafe { gfni_256(factors, sources, out, add) }
    done::<32>(sources, out)
}

fn avx2_pass(factors: &[&Factor; WIDTH], sources: &[&[u8]; WIDTH], out: &mut [u8], add: bool) -> usize {
    // SAFETY: as in `gfni_512_pass`.
    unsafe { avx2(factors, sources, out, add) }
    done::<32>(sources, out)
}

#[target_feature(enable = "avx512f,gfni")]
fn gfni_512(factors: &[&Factor; WIDTH], sources: &[&[u8]; WIDTH], out: &mut [u8], add: bool) {
    let [a, b, c, d] = factors.map(|factor| _mm512_set1_epi64(factor.matrix.cast_signed()));
    let [from_a, from_b, from_c, from_d] = sources.map(<[u8]>::as_ptr);
    let keep = if add { u64::MAX.cast_signed() } else { 0 };
    let keep = _mm512_set1_epi64(keep);
    for at in starts::<64>(sources, out) {
        // SAFETY: `starts` gives only places where 64 bytes are left in every
        // source and in the output. The loads and the store need no alignment.
        unsafe {
            let to = out.as_mut_ptr().add(at);
            let a = _mm512_gf2p8affine_epi64_epi8::<0>(_mm512_loadu_si512(from_a.add(at).cast()), a);
            let b = _mm512_gf2p8affine_epi64_epi8::<0>(_mm512_loadu_si512(from_b.add(at).cast()), b);
            let c = _mm512_gf2p8affine_epi64_epi8::<0>(_mm512_loadu_si512(from_c.add(at).cast()), c);
            let d = _mm512_gf2p8affine_epi64_epi8::<0>(_mm512_loadu_si512(from_d.add(at).cast()), d);
            let before = _mm512_and_si512(_mm512_loadu_si512(to.cast()), keep);
            // 0x96 is the exclusive or of all three.
            let sum = _mm512_ternarylogic_epi64::<0x96>(a, b, c);
            _mm512_storeu_si512(to.cast(), _mm512_ternarylogic_epi64::<0x96>(sum, d, before));
        }
    }
}

#[target_feature(enable = "avx2,gfni")]
fn gfni_256(factors: &[&Factor; WIDTH], sources: &[&[u8]; WIDTH], out: &mut [u8], add: bool) {
    let [a, b, c, d] = factors.map(|factor| _mm256_set1_epi64x(factor.matrix.cast_signed()));
    let [from_a, from_b, from_c, from_d] = sources.map(<[u8]>::as_ptr);
    let keep = _mm256_set1_epi64x(if add { -1 } else { 0 });
    for at in starts::<32>(sources, out) {
        // SAFETY: as in `gfni_512`, with 32 bytes.
        unsafe {
            let to = out.as_mut_ptr().add(at);
            let a = _mm256_gf2p8affine_epi64_epi8::<0>(_mm256_loadu_si256(from_a.add(at).cast()), a);
            let b = _mm256_gf2p8affine_epi64_epi8::<0>(_mm256_loadu_si256(from_b.add(at).cast()), b);
            let c = _mm256_gf2p8affine_epi64_epi8::<0>(_mm256_loadu_si256(from_c.add(at).cast()), c);
            let d = _mm256_gf2p8affine_epi64_epi8::<0>(_mm256_loadu_si256(from_d.add(at).cast()), d);
            let before = _mm256_and_si256(_mm256_loadu_si256(to.cast()), keep);
            let sum = _mm256_xor_si256(_mm256_xor_si256(a, b), _mm256_xor_si256(c, d));
            _mm256_storeu_si256(to.cast(), _mm256_xor_si256(sum, before));
        }
    }
}

#[target_feature(enable = "avx2")]
fn avx2(factors: &[&Factor; WIDTH], sources: &[&[u8]; WIDTH], out: &mut [u8], add: bool) {
    let table = |half: &[u8; 16]| {
        // SAFETY: the array is 16 bytes long, and the load needs no alignment.
        _mm256_broadcastsi128_si256(unsafe { _mm_loadu_si128(half.as_ptr().cast()) })
    };
    let tables = factors.map(|factor| (table(&factor.low), table(&factor.high)));
    let from = sources.map(<[u8]>::as_ptr);
    let low = _mm256_set1_epi8(15);
    let keep = _mm256_set1_epi64x(if add { -1 } else { 0 });
    for at in starts::<32>(sources, out) {
        // SAFETY: as in `gfni_512`, with 32 bytes.
        unsafe {
            let to = out.as_mut_ptr().add(at);
            let mut sum = _mm256_and_si256(_mm256_loadu_si256(to.cast()), keep);
            for (from, (lows, highs)) in from.iter().zip(&tables) {
                let bytes = _mm256_loadu_si256(from.add(at).cast());
                let high = _mm256_and_si256(_mm256_srli_epi64::<4>(bytes), low);
                let a = _mm256_shuffle_epi8(*lows, _mm256_and_si256(bytes, low));
                let b = _mm256_shuffle_epi8(*highs, high);
                sum = _mm256_xor_si256(sum, _mm256_xor_si256(a, b));
            }
            _mm256_storeu_si256(to.cast(), sum);
        }
    }
}
