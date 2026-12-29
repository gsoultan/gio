//! Four lanes in the registers of NEON, twice.
#![allow(unsafe_code)]

use std::arch::aarch64::*;

use super::{Compress, Inputs, States};
use crate::block::BLOCK;

pub fn version() -> Option<(&'static str, Compress)> {
    std::arch::is_aarch64_feature_detected!("neon").then_some(("NEON", neon_lanes as Compress))
}

fn neon_lanes(states: &mut States, inputs: &Inputs, used: usize) {
    let ([i0, i1, i2, i3, i4, i5, i6, i7], [a, b, c, d]) = (*inputs, states);
    let halves = [[i0, i1, i2, i3], [i4, i5, i6, i7]];
    let states = a.as_chunks_mut().0.iter_mut().zip(b.as_chunks_mut().0);
    let states = states.zip(c.as_chunks_mut().0).zip(d.as_chunks_mut().0);
    for ((((a, b), c), d), inputs) in states.zip(halves).take(used.div_ceil(4)) {
        // SAFETY: `version` offers this only to processors that have NEON.
        unsafe { neon([a, b, c, d], inputs) }
    }
}

#[target_feature(enable = "neon")]
#[inline]
fn load(from: &[u8; 16]) -> uint32x4_t {
    // SAFETY: the 16 bytes are there, and the load needs no alignment.
    vreinterpretq_u32_u8(unsafe { vld1q_u8(from.as_ptr()) })
}

/// Turns four words of each lane into four vectors that hold the same word of
/// every lane.
#[target_feature(enable = "neon")]
#[inline]
fn transpose(rows: [uint32x4_t; 4]) -> [uint32x4_t; 4] {
    let [r0, r1, r2, r3] = rows;
    let (a0, a1) = (vreinterpretq_u64_u32(vtrn1q_u32(r0, r1)), vreinterpretq_u64_u32(vtrn2q_u32(r0, r1)));
    let (a2, a3) = (vreinterpretq_u64_u32(vtrn1q_u32(r2, r3)), vreinterpretq_u64_u32(vtrn2q_u32(r2, r3)));
    [
        vreinterpretq_u32_u64(vtrn1q_u64(a0, a2)),
        vreinterpretq_u32_u64(vtrn1q_u64(a1, a3)),
        vreinterpretq_u32_u64(vtrn2q_u64(a0, a2)),
        vreinterpretq_u32_u64(vtrn2q_u64(a1, a3)),
    ]
}

/// The words of the next block: of each, those of every lane.
#[target_feature(enable = "neon")]
#[inline]
fn words(blocks: [&[u8; BLOCK]; 4]) -> [[uint32x4_t; 4]; 4] {
    let mut rows = [[vdupq_n_u32(0); 4]; 4];
    for (lane, block) in blocks.into_iter().enumerate() {
        for (row, part) in rows.iter_mut().zip(block.as_chunks().0) {
            if let Some(place) = row.get_mut(lane) {
                *place = load(part);
            }
        }
    }
    let [a, b, c, d] = rows;
    [transpose(a), transpose(b), transpose(c), transpose(d)]
}

macro_rules! function {
    (f, $b:ident, $c:ident, $d:ident) => {
        vbslq_u32($b, $c, $d)
    };
    (g, $b:ident, $c:ident, $d:ident) => {
        vbslq_u32($d, $b, $c)
    };
    (h, $b:ident, $c:ident, $d:ident) => {
        veorq_u32($b, veorq_u32($c, $d))
    };
    (i, $b:ident, $c:ident, $d:ident) => {
        veorq_u32($c, vornq_u32($b, $d))
    };
}

#[target_feature(enable = "neon")]
fn neon(states: [&mut [u32; 4]; 4], inputs: [&[[u8; BLOCK]]; 4]) {
    let get = |from: &[u32; 4]| {
        // SAFETY: the 16 bytes are there.
        unsafe { vld1q_u32(from.as_ptr()) }
    };
    let [to_a, to_b, to_c, to_d] = states;
    let (mut a, mut b, mut c, mut d) = (get(to_a), get(to_b), get(to_c), get(to_d));
    let [i0, i1, i2, i3] = inputs;
    for (((b0, b1), b2), b3) in i0.iter().zip(i1).zip(i2).zip(i3) {
        let words = words([b0, b1, b2, b3]);
        let start = (a, b, c, d);
        macro_rules! step {
            ($f:ident, $a:ident, $b:ident, $c:ident, $d:ident, $word:literal, $by:literal, $constant:literal) => {
                let sum = vaddq_u32($a, vaddq_u32(vdupq_n_u32($constant), words[$word / 4][$word % 4]));
                let sum = vaddq_u32(sum, function!($f, $b, $c, $d));
                $a = vaddq_u32(vsriq_n_u32::<{ 32 - $by }>(vshlq_n_u32::<$by>(sum), sum), $b);
            };
        }
        steps!(step, a, b, c, d);
        a = vaddq_u32(a, start.0);
        b = vaddq_u32(b, start.1);
        c = vaddq_u32(c, start.2);
        d = vaddq_u32(d, start.3);
    }
    for (to, value) in [(to_a, a), (to_b, b), (to_c, c), (to_d, d)] {
        // SAFETY: there is room for 16 bytes.
        unsafe { vst1q_u32(to.as_mut_ptr(), value) }
    }
}
