//! The version for 64-bit ARM: `TBL` looks up the products of both halves of a
//! byte.

use std::arch::aarch64::*;
use std::arch::is_aarch64_feature_detected;

use super::{Pass, WIDTH};
use crate::field::Factor;

pub fn version() -> Option<(&'static str, Pass)> {
    is_aarch64_feature_detected!("neon").then_some(("NEON", neon_pass as Pass))
}

/// How many bytes the vectors cover: whole ones only. Sources shorter than
/// `out`, which the caller rules out, would make it less.
fn done(sources: &[&[u8]; WIDTH], out: &[u8]) -> usize {
    sources.iter().fold(out.len(), |len, source| len.min(source.len())) & !15
}

fn neon_pass(factors: &[&Factor; WIDTH], sources: &[&[u8]; WIDTH], out: &mut [u8], add: bool) -> usize {
    // SAFETY: `version` offers this only to processors that have the feature.
    unsafe { neon(factors, sources, out, add) }
    done(sources, out)
}

#[target_feature(enable = "neon")]
fn neon(factors: &[&Factor; WIDTH], sources: &[&[u8]; WIDTH], out: &mut [u8], add: bool) {
    // SAFETY: the arrays are 16 bytes long.
    let tables =
        factors.map(|factor| unsafe { (vld1q_u8(factor.low.as_ptr()), vld1q_u8(factor.high.as_ptr())) });
    let from = sources.map(<[u8]>::as_ptr);
    let low = vdupq_n_u8(15);
    let keep = vdupq_n_u8(if add { 255 } else { 0 });
    for at in (0..done(sources, out)).step_by(16) {
        // SAFETY: `done` leaves only places where 16 bytes are left in every
        // source and in the output.
        unsafe {
            let to = out.as_mut_ptr().add(at);
            let mut sum = vandq_u8(vld1q_u8(to), keep);
            for (from, (lows, highs)) in from.iter().zip(&tables) {
                let bytes = vld1q_u8(from.add(at));
                let a = vqtbl1q_u8(*lows, vandq_u8(bytes, low));
                let b = vqtbl1q_u8(*highs, vshrq_n_u8::<4>(bytes));
                sum = veorq_u8(sum, veorq_u8(a, b));
            }
            vst1q_u8(to, sum);
        }
    }
}
