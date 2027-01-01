use std::num::NonZeroU8;

use crate::field::{inverse, mul, power};
use crate::{Mismatch, kernel};

/// How much of each shard is coded before going on to the next piece, so that
/// the data is still in the processor's nearest cache for the second parity
/// shard.
const PIECE: usize = 4 << 10;

/// Makes the parity shards of one layout.
#[derive(Clone, Debug)]
pub struct Coder {
    data: NonZeroU8,
    parity: u8,
    /// A row of `data` coefficients for each parity shard.
    rows: Box<[u8]>,
}

impl Coder {
    /// A coder for `data` data shards and `parity` parity shards, or nothing if
    /// that is more than 256 in all.
    #[must_use]
    pub fn new(data: NonZeroU8, parity: u8) -> Option<Self> {
        let width = usize::from(data.get());
        let total = width.checked_add(usize::from(parity)).filter(|total| *total <= 256)?;
        // The rows of a Vandermonde matrix: r^0, r^1, r^2 and so on in row r. Any
        // `data` of them can be inverted. Multiplied by the inverse of its top
        // square, the top becomes the identity, which leaves the data as it is,
        // and that property stays.
        let vandermonde = |row: usize, column: usize| power(row as u8, column as u8);
        let mut work = Vec::new();
        for row in 0..width {
            work.extend((0..width).map(|column| vandermonde(row, column)));
        }
        let mut top = Vec::new();
        invert(&mut work, width, &mut top)?;
        let mut rows = Vec::with_capacity(width.checked_mul(usize::from(parity))?);
        for row in width..total {
            for column in 0..width {
                let products = top.iter().skip(column).step_by(width).enumerate();
                rows.push(products.fold(0, |sum, (n, value)| sum ^ mul(vandermonde(row, n), *value)));
            }
        }
        Some(Self { data, parity, rows: rows.into() })
    }

    /// How many shards hold the data.
    #[must_use]
    pub const fn data(&self) -> NonZeroU8 {
        self.data
    }

    /// How many shards are parity.
    #[must_use]
    pub const fn parity(&self) -> u8 {
        self.parity
    }

    /// The coefficients of parity shard `n`, counted from zero.
    pub(crate) fn row(&self, n: usize) -> Option<&[u8]> {
        self.rows.chunks_exact(usize::from(self.data.get())).nth(n)
    }

    /// Computes the parity shards. `shards` holds the data shards and then the
    /// parity shards, all of one length. The first `skip` bytes of each are left
    /// alone; they are for a header.
    ///
    /// # Errors
    ///
    /// Fails if the number of shards is not that of the layout, or their lengths
    /// differ.
    pub fn encode<S: AsRef<[u8]> + AsMut<[u8]>>(
        &self,
        shards: &mut [S],
        skip: usize,
    ) -> Result<(), Mismatch> {
        let (data, parity) = shards.split_at_mut_checked(usize::from(self.data.get())).ok_or(Mismatch)?;
        let len = data.first().map_or(0, |shard| shard.as_ref().len());
        let even = data.iter().chain(&*parity).all(|shard| shard.as_ref().len() == len);
        if parity.len() != usize::from(self.parity) || !even {
            return Err(Mismatch);
        }
        for start in (skip..len).step_by(PIECE) {
            let range = start..start.saturating_add(PIECE).min(len);
            for (n, shard) in parity.iter_mut().enumerate() {
                let sources = data.iter().map(|shard| shard.as_ref().get(range.clone()).unwrap_or(&[]));
                let out = shard.as_mut().get_mut(range.clone()).ok_or(Mismatch)?;
                kernel::sum(self.row(n).ok_or(Mismatch)?, sources, out)?;
            }
        }
        Ok(())
    }

    /// Computes one parity shard, the `n`th from zero, or the same part of it if
    /// every data shard has only that part.
    ///
    /// # Errors
    ///
    /// Fails, with `out` in an unknown state, if there is no such shard, if
    /// `data` are not as many shards as the layout has, or if one is shorter
    /// than `out`.
    pub fn parity_shard<'a>(
        &self,
        n: u8,
        data: impl Iterator<Item = &'a [u8]>,
        out: &mut [u8],
    ) -> Result<(), Mismatch> {
        kernel::sum(self.row(n.into()).ok_or(Mismatch)?, data, out)
    }
}

/// Inverts the square matrix in `work`, which is `width` wide, into `out`. Leaves
/// `work` in ruins. Nothing comes back if it has no inverse.
pub fn invert(work: &mut [u8], width: usize, out: &mut Vec<u8>) -> Option<()> {
    out.clear();
    out.resize(work.len(), 0);
    out.iter_mut().step_by(width.checked_add(1)?).for_each(|diagonal| *diagonal = 1);
    for column in 0..width {
        // Put a row with something in this column in its place.
        let at = |row: usize| row.checked_mul(width);
        let pivot = (column..width).find(|row| {
            at(*row).and_then(|start| work.get(start.checked_add(column)?)).is_some_and(|v| *v != 0)
        })?;
        for matrix in [&mut *work, &mut *out] {
            if pivot != column {
                let (above, below) = matrix.split_at_mut_checked(at(pivot)?)?;
                let row = above.get_mut(at(column)?..)?.get_mut(..width)?;
                row.swap_with_slice(below.get_mut(..width)?);
            }
        }
        // Make that one, and all else in the column zero.
        let scale = inverse(*work.get(at(column)?.checked_add(column)?)?);
        for matrix in [&mut *work, &mut *out] {
            let row = matrix.get_mut(at(column)?..)?.get_mut(..width)?;
            row.iter_mut().for_each(|value| *value = mul(*value, scale));
        }
        for row in (0..width).filter(|row| *row != column) {
            let scale = *work.get(at(row)?.checked_add(column)?)?;
            for matrix in [&mut *work, &mut *out] {
                for n in 0..width {
                    let from = *matrix.get(at(column)?.checked_add(n)?)?;
                    *matrix.get_mut(at(row)?.checked_add(n)?)? ^= mul(from, scale);
                }
            }
        }
    }
    Some(())
}
