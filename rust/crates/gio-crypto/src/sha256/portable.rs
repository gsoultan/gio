//! SHA-256 in plain Rust.

use super::{ROUND, State};
use crate::block::BLOCK;

pub(super) fn compress(state: &mut State, blocks: &[[u8; BLOCK]]) {
    for block in blocks {
        let mut words = [0u32; 16];
        for (word, bytes) in words.iter_mut().zip(block.as_chunks::<4>().0) {
            *word = u32::from_be_bytes(*bytes);
        }
        let [mut a, mut b, mut c, mut d, mut e, mut f, mut g, mut h] = *state;
        for (i, constant) in ROUND.iter().enumerate() {
            // The last sixteen words are kept in a ring; the mask keeps every
            // index in it.
            #[allow(clippy::indexing_slicing)]
            let word = {
                let at = |back: usize| words[i.wrapping_sub(back) & 15];
                if i >= 16 {
                    let (w15, w2) = (at(15), at(2));
                    let s0 = w15.rotate_right(7) ^ w15.rotate_right(18) ^ (w15 >> 3);
                    let s1 = w2.rotate_right(17) ^ w2.rotate_right(19) ^ (w2 >> 10);
                    let next = at(16).wrapping_add(s0).wrapping_add(at(7)).wrapping_add(s1);
                    words[i & 15] = next;
                }
                words[i & 15]
            };
            let s1 = e.rotate_right(6) ^ e.rotate_right(11) ^ e.rotate_right(25);
            let choice = g ^ (e & (f ^ g));
            let t1 = h.wrapping_add(s1).wrapping_add(choice).wrapping_add(*constant).wrapping_add(word);
            let s0 = a.rotate_right(2) ^ a.rotate_right(13) ^ a.rotate_right(22);
            let majority = (a & b) ^ (c & (a ^ b));
            let t2 = s0.wrapping_add(majority);
            (h, g, f, e) = (g, f, e, d.wrapping_add(t1));
            (d, c, b, a) = (c, b, a, t1.wrapping_add(t2));
        }
        for (total, word) in state.iter_mut().zip([a, b, c, d, e, f, g, h]) {
            *total = total.wrapping_add(word);
        }
    }
}
