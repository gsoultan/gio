//! Eight lanes in the 256-bit registers of AVX2, and of AVX-512, which turns
//! bits and combines three values in one instruction.
#![allow(unsafe_code)]

use std::arch::x86_64::*;

use super::{Compress, Inputs, LANES, States};
use crate::block::BLOCK;

pub fn versions() -> [Option<(&'static str, Compress)>; 2] {
    let avx512 = is_x86_feature_detected!("avx512f") && is_x86_feature_detected!("avx512vl");
    let avx2 = is_x86_feature_detected!("avx2");
    [
        (avx512 && avx2).then_some(("AVX-512", avx512_lanes as Compress)),
        avx2.then_some(("AVX2", avx2_lanes as Compress)),
    ]
}

fn avx512_lanes(states: &mut States, inputs: &Inputs, _: usize) {
    // SAFETY: `versions` offers this only to processors that have the features.
    unsafe { avx512(states, inputs) }
}

fn avx2_lanes(states: &mut States, inputs: &Inputs, _: usize) {
    // SAFETY: as in `avx512_lanes`.
    unsafe { avx2(states, inputs) }
}

#[target_feature(enable = "avx2")]
#[inline]
fn load(from: &[u8; 32]) -> __m256i {
    // SAFETY: the 32 bytes are there, and the load needs no alignment.
    unsafe { _mm256_loadu_si256(from.as_ptr().cast()) }
}

#[target_feature(enable = "avx2")]
#[inline]
fn get(from: &[u32; LANES]) -> __m256i {
    // SAFETY: as in `load`.
    unsafe { _mm256_loadu_si256(from.as_ptr().cast()) }
}

#[target_feature(enable = "avx2")]
#[inline]
fn put(to: &mut [u32; LANES], value: __m256i) {
    // SAFETY: there is room for 32 bytes, and the store needs no alignment.
    unsafe { _mm256_storeu_si256(to.as_mut_ptr().cast(), value) }
}

/// Turns eight words of each lane into eight vectors that hold the same word of
/// every lane.
#[target_feature(enable = "avx2")]
#[inline]
fn transpose(rows: [__m256i; 8]) -> [__m256i; 8] {
    let [r0, r1, r2, r3, r4, r5, r6, r7] = rows;
    let (a0, a1) = (_mm256_unpacklo_epi32(r0, r1), _mm256_unpackhi_epi32(r0, r1));
    let (a2, a3) = (_mm256_unpacklo_epi32(r2, r3), _mm256_unpackhi_epi32(r2, r3));
    let (a4, a5) = (_mm256_unpacklo_epi32(r4, r5), _mm256_unpackhi_epi32(r4, r5));
    let (a6, a7) = (_mm256_unpacklo_epi32(r6, r7), _mm256_unpackhi_epi32(r6, r7));
    let (b0, b1) = (_mm256_unpacklo_epi64(a0, a2), _mm256_unpackhi_epi64(a0, a2));
    let (b2, b3) = (_mm256_unpacklo_epi64(a1, a3), _mm256_unpackhi_epi64(a1, a3));
    let (b4, b5) = (_mm256_unpacklo_epi64(a4, a6), _mm256_unpackhi_epi64(a4, a6));
    let (b6, b7) = (_mm256_unpacklo_epi64(a5, a7), _mm256_unpackhi_epi64(a5, a7));
    [
        _mm256_permute2x128_si256::<0x20>(b0, b4),
        _mm256_permute2x128_si256::<0x20>(b1, b5),
        _mm256_permute2x128_si256::<0x20>(b2, b6),
        _mm256_permute2x128_si256::<0x20>(b3, b7),
        _mm256_permute2x128_si256::<0x31>(b0, b4),
        _mm256_permute2x128_si256::<0x31>(b1, b5),
        _mm256_permute2x128_si256::<0x31>(b2, b6),
        _mm256_permute2x128_si256::<0x31>(b3, b7),
    ]
}

/// The words of the next block: of each, those of every lane.
#[target_feature(enable = "avx2")]
#[inline]
fn words(blocks: [&[u8; BLOCK]; LANES]) -> [[__m256i; 8]; 2] {
    let mut rows = [[_mm256_setzero_si256(); 8]; 2];
    let [low, high] = &mut rows;
    for ((low, high), block) in low.iter_mut().zip(high).zip(blocks) {
        if let [first, second] = block.as_chunks().0 {
            *low = load(first);
            *high = load(second);
        }
    }
    let [low, high] = rows;
    [transpose(low), transpose(high)]
}

/// The next block of every lane, until one has none.
fn next<'a>(inputs: &mut [std::slice::Iter<'a, [u8; BLOCK]>; LANES]) -> Option<[&'a [u8; BLOCK]; LANES]> {
    let [a, b, c, d, e, f, g, h] = inputs;
    Some([a.next()?, b.next()?, c.next()?, d.next()?, e.next()?, f.next()?, g.next()?, h.next()?])
}

macro_rules! lanes {
    ($name:ident, $features:literal, $turn:ident, $function:ident) => {
        #[target_feature(enable = $features)]
        fn $name(states: &mut States, inputs: &Inputs) {
            let [mut a, mut b, mut c, mut d] = [
                get(&states[0]),
                get(&states[1]),
                get(&states[2]),
                get(&states[3]),
            ];
            let mut inputs = inputs.map(|blocks| blocks.iter());
            while let Some(blocks) = next(&mut inputs) {
                let words = words(blocks);
                let start = (a, b, c, d);
                macro_rules! step {
                    ($f:ident, $a:ident, $b:ident, $c:ident, $d:ident, $word:literal, $by:literal, $constant:literal) => {
                        let constant = _mm256_set1_epi32(($constant as u32).cast_signed());
                        let sum = _mm256_add_epi32($a, _mm256_add_epi32(constant, words[$word / 8][$word % 8]));
                        let sum = _mm256_add_epi32(sum, $function!($f, $b, $c, $d));
                        $a = _mm256_add_epi32($turn!(sum, $by), $b);
                    };
                }
                steps!(step, a, b, c, d);
                a = _mm256_add_epi32(a, start.0);
                b = _mm256_add_epi32(b, start.1);
                c = _mm256_add_epi32(c, start.2);
                d = _mm256_add_epi32(d, start.3);
            }
            put(&mut states[0], a);
            put(&mut states[1], b);
            put(&mut states[2], c);
            put(&mut states[3], d);
        }
    };
}

macro_rules! turn_512 {
    ($x:ident, $by:literal) => {
        _mm256_rol_epi32::<$by>($x)
    };
}

// Each constant is the table of the function for three bits.
macro_rules! function_512 {
    (f, $b:ident, $c:ident, $d:ident) => {
        _mm256_ternarylogic_epi32::<0xca>($b, $c, $d)
    };
    (g, $b:ident, $c:ident, $d:ident) => {
        _mm256_ternarylogic_epi32::<0xca>($d, $b, $c)
    };
    (h, $b:ident, $c:ident, $d:ident) => {
        _mm256_ternarylogic_epi32::<0x96>($b, $c, $d)
    };
    (i, $b:ident, $c:ident, $d:ident) => {
        _mm256_ternarylogic_epi32::<0x39>($b, $c, $d)
    };
}

macro_rules! turn_256 {
    ($x:ident, $by:literal) => {
        _mm256_or_si256(_mm256_slli_epi32::<$by>($x), _mm256_srli_epi32::<{ 32 - $by }>($x))
    };
}

macro_rules! function_256 {
    (f, $b:ident, $c:ident, $d:ident) => {
        _mm256_xor_si256($d, _mm256_and_si256($b, _mm256_xor_si256($c, $d)))
    };
    (g, $b:ident, $c:ident, $d:ident) => {
        _mm256_xor_si256($c, _mm256_and_si256($d, _mm256_xor_si256($b, $c)))
    };
    (h, $b:ident, $c:ident, $d:ident) => {
        _mm256_xor_si256($b, _mm256_xor_si256($c, $d))
    };
    (i, $b:ident, $c:ident, $d:ident) => {
        _mm256_xor_si256($c, _mm256_or_si256($b, _mm256_xor_si256($d, _mm256_set1_epi32(-1))))
    };
}

lanes!(avx512, "avx2,avx512f,avx512vl", turn_512, function_512);
lanes!(avx2, "avx2", turn_256, function_256);
