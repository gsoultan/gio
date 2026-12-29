//! The version for every processor, and for the ends of the others' outputs.

use super::WIDTH;
use crate::field::Factor;

pub fn pass(factors: &[&Factor; WIDTH], sources: &[&[u8]; WIDTH], out: &mut [u8], add: bool) -> usize {
    if !add {
        out.fill(0);
    }
    for (factor, source) in factors.iter().zip(sources) {
        for (to, from) in out.iter_mut().zip(*source) {
            *to ^= factor.times(*from);
        }
    }
    out.len()
}
