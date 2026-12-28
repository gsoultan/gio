use gio_crypto::crc32c_append;

use crate::{CRC, Corrupt, FOOTER, Footer};

/// Checks a whole shard file that goes past in pieces of any length, without
/// holding a chunk in memory.
///
/// ```
/// # use gio_format::{Corrupt, Footer, Verifier};
/// # fn check(footer: Footer, pieces: &[&[u8]]) -> Result<(), Corrupt> {
/// let mut verifier = Verifier::new(footer);
/// for piece in pieces {
///     verifier.push(piece)?;
/// }
/// verifier.finish()
/// # }
/// ```
#[derive(Clone, Debug)]
pub struct Verifier {
    footer: Footer,
    encoded: [u8; FOOTER],
    /// The block whose chunk is being read, up to the number of blocks, after
    /// which comes the footer.
    block: u64,
    blocks: u64,
    /// Bytes read of the checksum, or of the footer.
    at: usize,
    want: [u8; CRC],
    crc: u32,
    /// Shard bytes of this chunk still to come.
    left: u64,
}

impl Verifier {
    /// Expects the file that ends in `footer`.
    #[must_use]
    pub fn new(footer: Footer) -> Self {
        Self {
            footer,
            encoded: footer.encode(),
            block: 0,
            blocks: footer.blocks(),
            at: 0,
            want: [0; CRC],
            crc: 0,
            left: footer.shard_len(0),
        }
    }

    /// Checks the next piece.
    ///
    /// # Errors
    ///
    /// Fails as soon as a chunk does not match its checksum, or the footer is
    /// another one. The verifier is of no use after that.
    pub fn push(&mut self, mut piece: &[u8]) -> Result<(), Corrupt> {
        while !piece.is_empty() {
            if self.block >= self.blocks {
                return self.push_footer(piece);
            }
            if self.at < CRC {
                for (to, from) in self.want.iter_mut().skip(self.at).zip(piece) {
                    *to = *from;
                }
                let n = CRC.saturating_sub(self.at).min(piece.len());
                self.at = self.at.saturating_add(n);
                piece = piece.get(n..).unwrap_or_default();
                continue;
            }
            let n = usize::try_from(self.left).unwrap_or(usize::MAX).min(piece.len());
            let (shard, rest) = piece.split_at_checked(n).unwrap_or((piece, &[]));
            self.crc = crc32c_append(self.crc, shard);
            self.left = self.left.saturating_sub(n as u64);
            piece = rest;
            if self.left == 0 {
                if self.crc != u32::from_be_bytes(self.want) {
                    return Err(Corrupt);
                }
                self.block = self.block.saturating_add(1);
                (self.at, self.crc) = (0, 0);
                self.left = self.footer.shard_len(self.block);
            }
        }
        Ok(())
    }

    fn push_footer(&mut self, piece: &[u8]) -> Result<(), Corrupt> {
        let end = self.at.checked_add(piece.len()).ok_or(Corrupt)?;
        if self.encoded.get(self.at..end) != Some(piece) {
            return Err(Corrupt);
        }
        self.at = end;
        Ok(())
    }

    /// The file has ended.
    ///
    /// # Errors
    ///
    /// Fails if it should have been longer.
    pub fn finish(&self) -> Result<(), Corrupt> {
        if self.block >= self.blocks && self.at == FOOTER { Ok(()) } else { Err(Corrupt) }
    }
}
