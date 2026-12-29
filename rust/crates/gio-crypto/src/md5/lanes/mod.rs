//! Several MD5s at once, each in its own lane of the vector registers.

use super::{Md5, compress};
use crate::block::BLOCK;

#[cfg(target_arch = "aarch64")]
mod aarch64;
#[cfg(target_arch = "x86_64")]
mod x86_64;

/// How many are done at once.
pub(super) const LANES: usize = 8;

/// The states: a of every lane, then b, c and d.
type States = [[u32; LANES]; 4];

/// The next blocks of every lane, as many in each.
type Inputs<'a> = [&'a [[u8; BLOCK]]; LANES];

/// Hashes the blocks of the first lanes, that many. What it does to the others
/// does not matter.
type Compress = fn(&mut States, &Inputs, usize);

/// A hash and what to add to it, or nothing.
type Job<'a> = Option<(&'a mut Md5, &'a [u8])>;

/// Every version that runs on this processor, fastest first.
fn versions() -> impl Iterator<Item = (&'static str, Compress)> {
    #[cfg(target_arch = "x86_64")]
    let fast = x86_64::versions();
    #[cfg(target_arch = "aarch64")]
    let fast = [aarch64::version()];
    #[cfg(not(any(target_arch = "x86_64", target_arch = "aarch64")))]
    let fast: [Option<(&str, Compress)>; 0] = [];
    fast.into_iter().flatten().chain([("one by one", one_by_one as Compress)])
}

fn one_by_one(states: &mut States, inputs: &Inputs, used: usize) {
    let [a, b, c, d] = states;
    let states = a.iter_mut().zip(b).zip(c).zip(d);
    for ((((a, b), c), d), blocks) in states.zip(inputs).take(used) {
        let mut state = [*a, *b, *c, *d];
        compress(&mut state, blocks);
        [*a, *b, *c, *d] = state;
    }
}

/// Adds to at most [`LANES`] hashes.
pub(super) fn update(jobs: &mut [Job]) {
    let (_, compress) = versions().next().unwrap_or(("one by one", one_by_one));
    update_with(compress, jobs);
}

fn update_with(compress: Compress, jobs: &mut [Job]) {
    if jobs.iter().flatten().count() > 1 {
        for (md5, data) in jobs.iter_mut().flatten() {
            if let Some((first, rest)) = data.split_at_checked(md5.blocks.missing()) {
                md5.update(first);
                *data = rest;
            }
        }
        while together(compress, jobs) {}
    }
    for (md5, data) in jobs.iter_mut().flatten() {
        md5.update(data);
    }
}

/// Hashes as many blocks as every hash has that has any. Returns whether there
/// were at least two of those; one is better off without this.
fn together(compress: Compress, jobs: &mut [Job]) -> bool {
    let mut inputs: Inputs = [&[]; LANES];
    let mut states: States = [[0; LANES]; 4];
    let mut used = 0usize;
    let mut count = usize::MAX;
    let [a, b, c, d] = &mut states;
    let mut lanes = inputs.iter_mut().zip(a).zip(b).zip(c).zip(d);
    for (md5, data) in jobs.iter().flatten().filter(|(_, data)| data.len() >= BLOCK) {
        let Some(((((input, a), b), c), d)) = lanes.next() else { break };
        [*a, *b, *c, *d] = md5.state;
        *input = data.as_chunks().0;
        count = count.min(input.len());
        used = used.wrapping_add(1);
    }
    if used < 2 {
        return false;
    }
    // Lanes without a hash repeat the first.
    let [first, ..] = inputs;
    for input in &mut inputs {
        let own = if input.is_empty() { first } else { *input };
        *input = own.get(..count).unwrap_or_default();
    }
    compress(&mut states, &inputs, used);
    let [a, b, c, d] = states;
    let mut lanes = a.into_iter().zip(b).zip(c).zip(d);
    for (md5, data) in jobs.iter_mut().flatten().filter(|(_, data)| data.len() >= BLOCK) {
        let Some((((a, b), c), d)) = lanes.next() else { break };
        md5.state = [a, b, c, d];
        md5.blocks.hashed(count);
        *data = data.get(count.wrapping_mul(BLOCK)..).unwrap_or_default();
    }
    true
}

#[cfg(test)]
mod tests {
    #![allow(clippy::unwrap_used, clippy::indexing_slicing, clippy::arithmetic_side_effects)]
    use super::*;
    use gio_test::prop::check;

    #[test]
    fn every_version_hashes_like_one() {
        for (name, compress) in versions() {
            println!("{name}");
            check(name, 300, |g| {
                let lanes = g.below(LANES + 1);
                let mut together = vec![Md5::new(); lanes];
                let mut alone = together.clone();
                for _ in 0..3 {
                    let pieces: Vec<Vec<u8>> = (0..lanes).map(|_| g.bytes(700)).collect();
                    let mut jobs: Vec<_> =
                        together.iter_mut().zip(pieces.iter().map(|p| &p[..])).map(Some).collect();
                    update_with(compress, &mut jobs);
                    for (md5, piece) in alone.iter_mut().zip(&pieces) {
                        md5.update(piece);
                    }
                }
                for (a, b) in together.iter().zip(&alone) {
                    assert_eq!(a.finish(), b.finish());
                }
            });
        }
    }
}
