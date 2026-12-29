//! Arithmetic in GF(2^8) with the polynomial x^8 + x^4 + x^3 + x^2 + 1.

/// The polynomial without its highest term.
const POLYNOMIAL: u8 = 0x1d;

const fn slow_mul(mut a: u8, mut b: u8) -> u8 {
    let mut out = 0;
    while b != 0 {
        if b & 1 != 0 {
            out ^= a;
        }
        a = (a << 1) ^ (if a & 0x80 != 0 { POLYNOMIAL } else { 0 });
        b >>= 1;
    }
    out
}

/// How to multiply by one number.
#[derive(Clone, Copy)]
pub struct Factor {
    /// Its products with 0 to 15.
    pub low: [u8; 16],
    /// Its products with 0, 16, 32 and so on.
    pub high: [u8; 16],
    /// The multiplication as a matrix of bits, as `GF2P8AFFINEQB` takes it: the
    /// highest byte holds the row of the product's lowest bit.
    #[cfg_attr(not(target_arch = "x86_64"), allow(dead_code, reason = "only x86-64 has the instruction"))]
    pub matrix: u64,
}

impl Factor {
    #[allow(clippy::indexing_slicing, clippy::arithmetic_side_effects, reason = "runs in the compiler")]
    const fn new(factor: u8) -> Self {
        let (mut low, mut high, mut matrix) = ([0; 16], [0; 16], 0);
        let mut n = 0;
        while n < 16 {
            low[n] = slow_mul(factor, n as u8);
            high[n] = slow_mul(factor, (n as u8) << 4);
            n += 1;
        }
        let mut column = 0;
        while column < 8 {
            let product = slow_mul(factor, 1 << column);
            let mut row = 0;
            while row < 8 {
                let bit = (product >> row & 1) as u64;
                matrix |= bit << ((7 - row) * 8 + column);
                row += 1;
            }
            column += 1;
        }
        Self { low, high, matrix }
    }

    /// The product with `value`.
    pub fn times(&self, value: u8) -> u8 {
        let nibble = |table: &[u8; 16], n: u8| table.get(usize::from(n)).copied().unwrap_or(0);
        nibble(&self.low, value & 15) ^ nibble(&self.high, value >> 4)
    }
}

static FACTORS: [Factor; 256] = {
    let mut out = [Factor::new(0); 256];
    let mut n = 1;
    #[allow(clippy::indexing_slicing, clippy::arithmetic_side_effects, reason = "runs in the compiler")]
    while n < 256 {
        out[n] = Factor::new(n as u8);
        n += 1;
    }
    out
};

/// The [`Factor`] of a number.
pub fn factor(number: u8) -> &'static Factor {
    static ZERO: Factor = Factor::new(0);
    FACTORS.get(usize::from(number)).unwrap_or(&ZERO)
}

pub fn mul(a: u8, b: u8) -> u8 {
    factor(a).times(b)
}

/// The number whose product with `a` is one. Zero has none, and gives zero.
pub fn inverse(a: u8) -> u8 {
    // a^255 = 1, so a^254 is the inverse.
    power(a, 254)
}

pub fn power(a: u8, exponent: u8) -> u8 {
    let (mut out, mut square, mut left) = (1, a, exponent);
    while left != 0 {
        if left & 1 != 0 {
            out = mul(out, square);
        }
        square = mul(square, square);
        left >>= 1;
    }
    out
}

#[cfg(test)]
mod tests {
    #![allow(clippy::arithmetic_side_effects)]
    use super::*;

    #[test]
    fn tables_match_the_definition() {
        for a in 0..=255 {
            for b in 0..=255 {
                assert_eq!(mul(a, b), slow_mul(a, b), "{a} * {b}");
            }
        }
    }

    #[test]
    fn matrices_match_the_definition() {
        for a in 0..=255 {
            let rows = factor(a).matrix.to_be_bytes();
            for b in 0..=255u8 {
                let product = rows
                    .iter()
                    .enumerate()
                    .fold(0, |out, (n, row)| out | ((row & b).count_ones() as u8 & 1) << n);
                assert_eq!(product, slow_mul(a, b), "{a} * {b}");
            }
        }
    }

    #[test]
    fn inverses_and_powers() {
        assert_eq!((inverse(0), power(0, 0), power(7, 1), power(2, 8)), (0, 1, 7, POLYNOMIAL));
        for a in 1..=255 {
            assert_eq!(mul(a, inverse(a)), 1, "{a}");
        }
    }
}
