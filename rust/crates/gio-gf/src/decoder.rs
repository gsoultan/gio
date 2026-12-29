use crate::coder::invert;
use crate::{Coder, Mismatch, kernel};

/// Makes missing data shards from the shards that are left.
///
/// Meant to be kept: what it worked out for one set of shards serves until
/// another is asked for, and then its memory serves again.
#[derive(Clone, Debug, Default)]
pub struct Decoder {
    /// The layout and the shards that `rows` is for.
    layout: (u8, u8),
    have: Vec<u8>,
    /// For each data shard, the coefficients of the shards in `have`.
    rows: Vec<u8>,
    work: Vec<u8>,
}

impl Decoder {
    /// A decoder that has worked nothing out yet.
    #[must_use]
    pub const fn new() -> Self {
        Self { layout: (0, 0), have: Vec::new(), rows: Vec::new(), work: Vec::new() }
    }

    /// Prepares to decode from the shards whose indexes are in `have`: as many
    /// different ones as there are data shards. Their order is that in which
    /// [`Decoder::shard`] will be given them.
    ///
    /// # Errors
    ///
    /// Fails if they are too few or too many, not different, or not in the
    /// layout.
    pub fn prepare(&mut self, coder: &Coder, have: impl Iterator<Item = u8> + Clone) -> Result<(), Mismatch> {
        let layout = (coder.data().get(), coder.parity());
        if self.layout == layout && have.clone().eq(self.have.iter().copied()) {
            return Ok(());
        }
        let width = usize::from(layout.0);
        self.layout = (0, 0);
        self.have.clear();
        self.work.clear();
        for index in have {
            self.add(coder, index)?;
        }
        if self.have.len() != width {
            return Err(Mismatch);
        }
        invert(&mut self.work, width, &mut self.rows).ok_or(Mismatch)?;
        self.layout = layout;
        Ok(())
    }

    /// Adds the row of a shard to the matrix that will be inverted.
    fn add(&mut self, coder: &Coder, index: u8) -> Result<(), Mismatch> {
        let data = coder.data().get();
        if self.have.len() == usize::from(data) || self.have.contains(&index) {
            return Err(Mismatch);
        }
        self.have.push(index);
        match index.checked_sub(data) {
            None => self.work.extend((0..data).map(|column| u8::from(column == index))),
            Some(n) => self.work.extend_from_slice(coder.row(usize::from(n)).ok_or(Mismatch)?),
        }
        Ok(())
    }

    /// Computes data shard `index`, or a part of it, into `out`. `sources` are
    /// the same part of the shards given to [`Decoder::prepare`], in that order.
    ///
    /// # Errors
    ///
    /// Fails if nothing is prepared, there is no such data shard, or the sources
    /// are too few, too many, or shorter than `out`.
    pub fn shard<'a>(
        &self,
        index: u8,
        sources: impl Iterator<Item = &'a [u8]>,
        out: &mut [u8],
    ) -> Result<(), Mismatch> {
        let width = usize::from(self.layout.0).max(1);
        let row = self.rows.chunks_exact(width).nth(usize::from(index)).filter(|_| self.layout.0 > 0);
        kernel::sum(row.ok_or(Mismatch)?, sources, out)
    }
}
