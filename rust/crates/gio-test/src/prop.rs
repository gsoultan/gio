//! Property tests: a check that must hold for any input, run on many random
//! ones.
//!
//! ```
//! gio_test::prop::check("reversing twice changes nothing", 200, |g| {
//!     let data = g.bytes(100);
//!     let mut twice = data.clone();
//!     twice.reverse();
//!     twice.reverse();
//!     assert_eq!(twice, data);
//! });
//! ```
//!
//! A failure prints the seed. Set `GIO_PROP_SEED` to run just that input again,
//! and `GIO_PROP_CASES` to run more or fewer inputs than a test asks for.

use std::panic::{AssertUnwindSafe, catch_unwind, resume_unwind};

use crate::data::SplitMix;

/// Makes the random parts of one input.
pub struct Gen {
    random: SplitMix,
    /// From 0 to 100: how much of the largest size to use.
    scale: u64,
}

impl Gen {
    /// 64 random bits. One in four is a number at an edge, where bugs are.
    pub fn u64(&mut self) -> u64 {
        let bits = self.random.next_u64();
        match self.random.next_u64() % 16 {
            0 => 0,
            1 => u64::MAX,
            2 => 1 << (bits % 64),
            3 => (1 << (bits % 64)) - 1,
            _ => bits >> (self.random.next_u64() % 64),
        }
    }

    /// A number below `end`, each as likely as the others.
    ///
    /// # Panics
    ///
    /// Panics if `end` is zero.
    pub fn below(&mut self, end: usize) -> usize {
        (self.random.next_u64() % end as u64) as usize
    }

    /// A size up to `max`. Early inputs are small, so that the first failure
    /// is too.
    pub fn size(&mut self, max: usize) -> usize {
        let max = (max as u64 * self.scale).div_ceil(100);
        (self.random.next_u64() % (max + 1)) as usize
    }

    /// Up to `max` random bytes.
    pub fn bytes(&mut self, max: usize) -> Vec<u8> {
        let len = self.size(max);
        crate::data::bytes(self.random.next_u64(), len)
    }

    /// One of `items`.
    ///
    /// # Panics
    ///
    /// Panics if there are none.
    pub fn pick<'a, T>(&mut self, items: &'a [T]) -> &'a T {
        &items[self.below(items.len())]
    }

    /// `data` in pieces of random sizes, some of them empty.
    pub fn split<'a>(&mut self, mut data: &'a [u8]) -> Vec<&'a [u8]> {
        let mut out = Vec::new();
        while !data.is_empty() {
            let longest = if self.below(2) == 0 { 9 } else { data.len() };
            let (piece, rest) = data.split_at(self.below(longest.min(data.len()) + 1));
            out.push(piece);
            data = rest;
        }
        out
    }

    /// `data` with a few bits flipped, bytes removed or bytes added.
    pub fn damage(&mut self, data: &mut Vec<u8>) {
        for _ in 0..=self.below(3) {
            let at = self.below(data.len() + 1);
            match self.below(4) {
                0 => data.truncate(at),
                1 => data.insert(at, self.random.next_u64() as u8),
                _ if at < data.len() => data[at] ^= 1 << self.below(8),
                _ => {}
            }
        }
    }
}

fn env(name: &str) -> Option<u64> {
    let value = std::env::var(name).ok()?;
    Some(value.parse().unwrap_or_else(|_| panic!("{name} must be a number, not {value:?}")))
}

/// Runs `property` on `cases` random inputs.
///
/// # Panics
///
/// Panics with the property's own message if it fails, after printing the
/// seed of the input.
pub fn check(name: &str, cases: u32, property: impl Fn(&mut Gen)) {
    // Under Miri every step costs hundreds of times more.
    let cases =
        env("GIO_PROP_CASES").unwrap_or(u64::from(if cfg!(miri) { cases.div_ceil(100) } else { cases }));
    let one = env("GIO_PROP_SEED");
    for case in 0..if one.is_some() { 1 } else { cases } {
        // The name is part of the seed, so that tests do not all try the same.
        let seed = one.unwrap_or_else(|| {
            (name.bytes().fold(case, |seed, byte| SplitMix(seed ^ u64::from(byte)).next_u64()) >> 1) / 101
                * 101
                + (case * 100).div_ceil(cases)
        });
        let mut input = Gen { random: SplitMix(seed), scale: seed % 101 };
        if let Err(panic) = catch_unwind(AssertUnwindSafe(|| property(&mut input))) {
            eprintln!("{name}: failed on input {case}; run it again with GIO_PROP_SEED={seed}");
            resume_unwind(panic);
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::cell::{Cell, RefCell};

    #[test]
    fn inputs_are_reproducible_and_grow() {
        let run = || {
            let sizes = RefCell::new(Vec::new());
            check("sizes", 200, |g| sizes.borrow_mut().push(g.bytes(1000).len()));
            sizes.into_inner()
        };
        let sizes = run();
        assert_eq!(sizes, run());
        if !cfg!(miri) {
            assert!(sizes[..10].iter().all(|size| *size <= 60), "{:?}", &sizes[..10]);
            assert!(sizes[100..].iter().any(|size| *size > 700));
        }
    }

    #[test]
    fn a_failure_is_passed_on() {
        let runs = Cell::new(0);
        let failed = catch_unwind(AssertUnwindSafe(|| {
            check("fails", 100, |_| {
                runs.set(runs.get() + 1);
                panic!("on purpose");
            });
        }));
        assert!(failed.is_err());
        assert_eq!(runs.get(), 1);
    }

    #[test]
    fn pieces_make_the_whole() {
        check("pieces", 200, |g| {
            let data = g.bytes(300);
            assert_eq!(g.split(&data).concat(), data);
        });
    }
}
