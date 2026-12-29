//! MD5 (RFC 1321), which S3 uses for ETags. It protects against accidents,
//! not attackers.

use crate::block::{BLOCK, Blocks};

/// The 64 steps of a block: the function, the state in its order for the step,
/// the word, how far to turn, and the constant.
#[rustfmt::skip]
macro_rules! steps {
    ($step:ident, $a:ident, $b:ident, $c:ident, $d:ident) => {
        $step!(f, $a, $b, $c, $d, 0, 7, 0xd76aa478);
        $step!(f, $d, $a, $b, $c, 1, 12, 0xe8c7b756);
        $step!(f, $c, $d, $a, $b, 2, 17, 0x242070db);
        $step!(f, $b, $c, $d, $a, 3, 22, 0xc1bdceee);
        $step!(f, $a, $b, $c, $d, 4, 7, 0xf57c0faf);
        $step!(f, $d, $a, $b, $c, 5, 12, 0x4787c62a);
        $step!(f, $c, $d, $a, $b, 6, 17, 0xa8304613);
        $step!(f, $b, $c, $d, $a, 7, 22, 0xfd469501);
        $step!(f, $a, $b, $c, $d, 8, 7, 0x698098d8);
        $step!(f, $d, $a, $b, $c, 9, 12, 0x8b44f7af);
        $step!(f, $c, $d, $a, $b, 10, 17, 0xffff5bb1);
        $step!(f, $b, $c, $d, $a, 11, 22, 0x895cd7be);
        $step!(f, $a, $b, $c, $d, 12, 7, 0x6b901122);
        $step!(f, $d, $a, $b, $c, 13, 12, 0xfd987193);
        $step!(f, $c, $d, $a, $b, 14, 17, 0xa679438e);
        $step!(f, $b, $c, $d, $a, 15, 22, 0x49b40821);
        $step!(g, $a, $b, $c, $d, 1, 5, 0xf61e2562);
        $step!(g, $d, $a, $b, $c, 6, 9, 0xc040b340);
        $step!(g, $c, $d, $a, $b, 11, 14, 0x265e5a51);
        $step!(g, $b, $c, $d, $a, 0, 20, 0xe9b6c7aa);
        $step!(g, $a, $b, $c, $d, 5, 5, 0xd62f105d);
        $step!(g, $d, $a, $b, $c, 10, 9, 0x02441453);
        $step!(g, $c, $d, $a, $b, 15, 14, 0xd8a1e681);
        $step!(g, $b, $c, $d, $a, 4, 20, 0xe7d3fbc8);
        $step!(g, $a, $b, $c, $d, 9, 5, 0x21e1cde6);
        $step!(g, $d, $a, $b, $c, 14, 9, 0xc33707d6);
        $step!(g, $c, $d, $a, $b, 3, 14, 0xf4d50d87);
        $step!(g, $b, $c, $d, $a, 8, 20, 0x455a14ed);
        $step!(g, $a, $b, $c, $d, 13, 5, 0xa9e3e905);
        $step!(g, $d, $a, $b, $c, 2, 9, 0xfcefa3f8);
        $step!(g, $c, $d, $a, $b, 7, 14, 0x676f02d9);
        $step!(g, $b, $c, $d, $a, 12, 20, 0x8d2a4c8a);
        $step!(h, $a, $b, $c, $d, 5, 4, 0xfffa3942);
        $step!(h, $d, $a, $b, $c, 8, 11, 0x8771f681);
        $step!(h, $c, $d, $a, $b, 11, 16, 0x6d9d6122);
        $step!(h, $b, $c, $d, $a, 14, 23, 0xfde5380c);
        $step!(h, $a, $b, $c, $d, 1, 4, 0xa4beea44);
        $step!(h, $d, $a, $b, $c, 4, 11, 0x4bdecfa9);
        $step!(h, $c, $d, $a, $b, 7, 16, 0xf6bb4b60);
        $step!(h, $b, $c, $d, $a, 10, 23, 0xbebfbc70);
        $step!(h, $a, $b, $c, $d, 13, 4, 0x289b7ec6);
        $step!(h, $d, $a, $b, $c, 0, 11, 0xeaa127fa);
        $step!(h, $c, $d, $a, $b, 3, 16, 0xd4ef3085);
        $step!(h, $b, $c, $d, $a, 6, 23, 0x04881d05);
        $step!(h, $a, $b, $c, $d, 9, 4, 0xd9d4d039);
        $step!(h, $d, $a, $b, $c, 12, 11, 0xe6db99e5);
        $step!(h, $c, $d, $a, $b, 15, 16, 0x1fa27cf8);
        $step!(h, $b, $c, $d, $a, 2, 23, 0xc4ac5665);
        $step!(i, $a, $b, $c, $d, 0, 6, 0xf4292244);
        $step!(i, $d, $a, $b, $c, 7, 10, 0x432aff97);
        $step!(i, $c, $d, $a, $b, 14, 15, 0xab9423a7);
        $step!(i, $b, $c, $d, $a, 5, 21, 0xfc93a039);
        $step!(i, $a, $b, $c, $d, 12, 6, 0x655b59c3);
        $step!(i, $d, $a, $b, $c, 3, 10, 0x8f0ccc92);
        $step!(i, $c, $d, $a, $b, 10, 15, 0xffeff47d);
        $step!(i, $b, $c, $d, $a, 1, 21, 0x85845dd1);
        $step!(i, $a, $b, $c, $d, 8, 6, 0x6fa87e4f);
        $step!(i, $d, $a, $b, $c, 15, 10, 0xfe2ce6e0);
        $step!(i, $c, $d, $a, $b, 6, 15, 0xa3014314);
        $step!(i, $b, $c, $d, $a, 13, 21, 0x4e0811a1);
        $step!(i, $a, $b, $c, $d, 4, 6, 0xf7537e82);
        $step!(i, $d, $a, $b, $c, 11, 10, 0xbd3af235);
        $step!(i, $c, $d, $a, $b, 2, 15, 0x2ad7d2bb);
        $step!(i, $b, $c, $d, $a, 9, 21, 0xeb86d391);
    };
}

mod lanes;

type State = [u32; 4];

/// An MD5 in progress.
#[derive(Clone)]
pub struct Md5 {
    state: State,
    blocks: Blocks,
}

impl Md5 {
    /// How many [`Md5::update_all`] works on at once.
    pub const AT_ONCE: usize = lanes::LANES;

    /// Starts a hash.
    #[must_use]
    pub const fn new() -> Self {
        Self { state: [0x67452301, 0xefcdab89, 0x98badcfe, 0x10325476], blocks: Blocks::new() }
    }

    /// The hash of `data`.
    #[must_use]
    pub fn digest(data: &[u8]) -> [u8; 16] {
        let mut hash = Self::new();
        hash.update(data);
        hash.finish()
    }

    /// Adds the next piece of data.
    pub fn update(&mut self, data: &[u8]) {
        self.blocks.update(data, |blocks| compress(&mut self.state, blocks));
    }

    /// Adds to each hash its next piece of data.
    ///
    /// MD5 cannot use what a processor can do at once, because every step needs
    /// the one before. Several of them together can: eight take little longer
    /// than one.
    pub fn update_all<'a>(jobs: impl IntoIterator<Item = (&'a mut Self, &'a [u8])>) {
        let mut jobs = jobs.into_iter();
        loop {
            let mut some = [const { None }; Self::AT_ONCE];
            some.iter_mut().zip(&mut jobs).for_each(|(place, job)| *place = Some(job));
            let last = some.iter().any(Option::is_none);
            lanes::update(&mut some);
            if last {
                return;
            }
        }
    }

    /// The hash of everything added so far.
    #[must_use]
    pub fn finish(&self) -> [u8; 16] {
        let mut state = self.state;
        self.blocks.finish(u64::to_le_bytes, |blocks| compress(&mut state, blocks));
        let mut out = [0; 16];
        for (to, word) in out.as_chunks_mut().0.iter_mut().zip(state) {
            *to = word.to_le_bytes();
        }
        out
    }
}

impl Default for Md5 {
    fn default() -> Self {
        Self::new()
    }
}

/// Returns `x`, and keeps the compiler from moving additions across it.
///
/// Every step waits for the one before, so MD5 is as fast as the longest chain
/// of dependent instructions. Adding the terms that are known early first, and
/// those that need the last result late, makes that chain shorter. Additions
/// may be done in any order, and without this the compiler picks a worse one.
#[inline(always)]
fn in_order(x: u32) -> u32 {
    #[cfg(all(any(target_arch = "x86_64", target_arch = "aarch64"), not(miri)))]
    {
        let mut x = x;
        // SAFETY: there are no instructions; the value stays in its register.
        #[allow(unsafe_code)]
        unsafe {
            // The comment is only there because an operand must be named.
            #[cfg(target_arch = "x86_64")]
            core::arch::asm!("/* {0:e} */", inout(reg) x, options(pure, nomem, nostack, preserves_flags));
            #[cfg(target_arch = "aarch64")]
            core::arch::asm!("/* {0:w} */", inout(reg) x, options(pure, nomem, nostack, preserves_flags));
        }
        x
    }
    #[cfg(not(all(any(target_arch = "x86_64", target_arch = "aarch64"), not(miri))))]
    x
}

// Each adds its function of b, c and d to `sum`. `b` is the result of the step
// before, so what does not need it goes first.
macro_rules! f {
    ($sum:expr, $b:ident, $c:ident, $d:ident) => {
        in_order($sum).wrapping_add($d ^ ($b & ($c ^ $d)))
    };
}
macro_rules! g {
    // The two halves of (b & d) | (c & !d) never overlap, so they can be added.
    ($sum:expr, $b:ident, $c:ident, $d:ident) => {
        in_order($sum.wrapping_add($c & !$d)).wrapping_add($b & $d)
    };
}
macro_rules! h {
    ($sum:expr, $b:ident, $c:ident, $d:ident) => {
        in_order($sum).wrapping_add(($c ^ $d) ^ $b)
    };
}
macro_rules! i {
    ($sum:expr, $b:ident, $c:ident, $d:ident) => {
        in_order($sum).wrapping_add($c ^ ($b | !$d))
    };
}

fn compress(state: &mut State, blocks: &[[u8; BLOCK]]) {
    let [mut a, mut b, mut c, mut d] = *state;
    for block in blocks {
        let mut words = [0u32; 16];
        for (word, bytes) in words.iter_mut().zip(block.as_chunks::<4>().0) {
            *word = u32::from_le_bytes(*bytes);
        }
        macro_rules! step {
            ($f:ident, $a:ident, $b:ident, $c:ident, $d:ident, $word:literal, $turn:literal, $constant:literal) => {
                $a = $f!($a.wrapping_add($constant).wrapping_add(words[$word]), $b, $c, $d)
                    .rotate_left($turn)
                    .wrapping_add($b)
            };
        }
        let start = (a, b, c, d);
        steps!(step, a, b, c, d);
        a = a.wrapping_add(start.0);
        b = b.wrapping_add(start.1);
        c = c.wrapping_add(start.2);
        d = d.wrapping_add(start.3);
    }
    *state = [a, b, c, d];
}
