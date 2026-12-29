//! Sums of products: the one loop that all coding is made of.

use crate::Mismatch;
use crate::field::{Factor, factor};

#[cfg(target_arch = "aarch64")]
mod aarch64;
mod portable;
#[cfg(target_arch = "x86_64")]
mod x86_64;

/// How many products are added up in one pass over the output. More need more
/// registers than some processors have.
const WIDTH: usize = 4;

/// One pass: factors, sources at least as long as the output, the output, and
/// whether to add to what is there. Returns how much of the output it did.
type Pass = fn(&[&Factor; WIDTH], &[&[u8]; WIDTH], &mut [u8], bool) -> usize;

/// Every version that runs on this processor, fastest first.
fn versions() -> impl Iterator<Item = (&'static str, Pass)> {
    #[cfg(target_arch = "x86_64")]
    let fast = x86_64::versions();
    #[cfg(target_arch = "aarch64")]
    let fast = [aarch64::version()];
    #[cfg(not(any(target_arch = "x86_64", target_arch = "aarch64")))]
    let fast: [Option<(&str, Pass)>; 0] = [];
    fast.into_iter().flatten().chain([("portable", portable::pass as Pass)])
}

fn best() -> (&'static str, Pass) {
    versions().next().unwrap_or(("portable", portable::pass))
}

/// The name of the version in use, for logs and benchmarks.
#[must_use]
pub fn path() -> &'static str {
    best().0
}

/// Sets `out` to the sum of each source times its coefficient. The sources must
/// be as many as the coefficients and at least as long as `out`.
pub fn sum<'a>(
    coefficients: &[u8],
    sources: impl Iterator<Item = &'a [u8]>,
    out: &mut [u8],
) -> Result<(), Mismatch> {
    sum_with(best().1, coefficients, sources, out)
}

fn sum_with<'a>(
    pass: Pass,
    coefficients: &[u8],
    mut sources: impl Iterator<Item = &'a [u8]>,
    out: &mut [u8],
) -> Result<(), Mismatch> {
    let mut add = false;
    for group in coefficients.chunks(WIDTH) {
        // Places without a source multiply whatever is there by zero.
        let first = sources.next().ok_or(Mismatch)?;
        let (mut factors, mut from) = ([factor(0); WIDTH], [first; WIDTH]);
        for (n, ((to, place), coefficient)) in factors.iter_mut().zip(&mut from).zip(group).enumerate() {
            *to = factor(*coefficient);
            if n > 0 {
                *place = sources.next().ok_or(Mismatch)?;
            }
        }
        if from.iter().any(|source| source.len() < out.len()) {
            return Err(Mismatch);
        }
        let done = pass(&factors, &from, out, add);
        let from = from.map(|source| source.get(done..).unwrap_or(&[]));
        portable::pass(&factors, &from, out.get_mut(done..).unwrap_or(&mut []), add);
        add = true;
    }
    if !add {
        out.fill(0);
    }
    if sources.next().is_some() { Err(Mismatch) } else { Ok(()) }
}

#[cfg(test)]
mod tests {
    #![allow(clippy::unwrap_used, clippy::indexing_slicing, clippy::arithmetic_side_effects)]
    use super::*;
    use crate::field::mul;
    use gio_test::prop::check;

    #[test]
    fn every_version_adds_up_products() {
        println!("using {}", path());
        for (name, pass) in versions() {
            check(name, 400, |g| {
                let len = g.size(700);
                let coefficients = g.bytes(10);
                let sources: Vec<Vec<u8>> = coefficients
                    .iter()
                    .map(|_| {
                        let mut source = vec![0; len + g.below(3)];
                        source.fill_with(|| g.below(256) as u8);
                        source
                    })
                    .collect();
                // Unaligned, and with bytes on both sides that must stay.
                let start = g.below(65);
                let mut out = vec![0xaa; start + len + 5];
                let given = sources.iter().map(|source| &source[..]);
                sum_with(pass, &coefficients, given, &mut out[start..start + len]).unwrap();
                for (n, byte) in out.iter().enumerate() {
                    let want = match n.checked_sub(start).filter(|at| *at < len) {
                        Some(at) => {
                            coefficients.iter().zip(&sources).fold(0, |sum, (c, s)| sum ^ mul(*c, s[at]))
                        }
                        None => 0xaa,
                    };
                    assert_eq!(*byte, want, "byte {n}, output at {start} of length {len}");
                }
            });
        }
    }

    #[test]
    fn sources_must_fit() {
        let (long, short) = (&[1; 10][..], &[1; 9][..]);
        let mut out = [0; 10];
        assert_eq!(sum(&[1, 2], [long].into_iter(), &mut out), Err(Mismatch));
        assert_eq!(sum(&[1, 2], [long, short].into_iter(), &mut out), Err(Mismatch));
        assert_eq!(sum(&[1], [long, long].into_iter(), &mut out), Err(Mismatch));
        assert_eq!(sum(&[1], [].into_iter(), &mut out), Err(Mismatch));
        assert_eq!(sum(&[1, 1], [long, long].into_iter(), &mut out), Ok(()));
        assert_eq!(out, [0; 10]);
    }
}
