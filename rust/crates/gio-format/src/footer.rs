use core::num::{NonZeroU8, NonZeroU64};

use gio_crypto::crc32c;

use crate::Corrupt;

/// The length of the footer at the end of a shard file.
pub const FOOTER: usize = 64;
/// The length of the checksum in front of every chunk.
pub const CRC: usize = 4;

const MAGIC: [u8; 4] = *b"GIOS";
const VERSION: u8 = 1;

/// Describes a blob's layout. Every shard file ends with one, so any one shard
/// describes the whole blob.
///
/// A blob is cut into blocks and every block into `data` shards, to which
/// `parity` more are computed. A shard file holds its shard of every block:
///
/// ```text
/// chunk 0 | chunk 1 | ... | footer
/// chunk = CRC-32C (4 bytes, big endian) | shard bytes
/// ```
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub struct Footer {
    /// Data shards per block.
    pub data: NonZeroU8,
    /// Parity shards per block.
    pub parity: u8,
    /// Which of them this file holds, from zero.
    pub index: u8,
    /// The length of every block but the last. At most `i64::MAX`.
    pub block: NonZeroU64,
    /// The blob's length. At most `i64::MAX`.
    pub size: u64,
    /// The blob's MD5.
    pub md5: [u8; 16],
}

impl Footer {
    /// Data and parity shards together.
    #[must_use]
    pub fn shards(&self) -> u16 {
        // Two bytes cannot overflow it.
        u16::from(self.data.get()).saturating_add(u16::from(self.parity))
    }

    /// How many blocks the blob has.
    #[must_use]
    pub fn blocks(&self) -> u64 {
        div_ceil(self.size, self.block)
    }

    /// The length of the shard of block `block`, zero past the last block.
    #[must_use]
    pub fn shard_len(&self, block: u64) -> u64 {
        let start = block.saturating_mul(self.block.get());
        let len = self.size.saturating_sub(start).min(self.block.get());
        div_ceil(len, NonZeroU64::from(self.data))
    }

    /// Where the chunk of block `block` starts in the shard file. `None` if no
    /// file can be that long.
    #[must_use]
    pub fn chunk_offset(&self, block: u64) -> Option<u64> {
        let full = div_ceil(self.block.get(), NonZeroU64::from(self.data));
        block.checked_mul(full.checked_add(CRC as u64)?)
    }

    /// The length of the shard file. `None` if no file can be that long.
    #[must_use]
    pub fn file_size(&self) -> Option<u64> {
        let Some(last) = self.blocks().checked_sub(1) else { return Some(FOOTER as u64) };
        let chunk = self.shard_len(last).checked_add(CRC as u64)?;
        self.chunk_offset(last)?.checked_add(chunk)?.checked_add(FOOTER as u64)
    }

    /// The footer's bytes.
    #[must_use]
    pub fn encode(&self) -> [u8; FOOTER] {
        let mut out = [0; FOOTER];
        let fields = [
            &MAGIC[..],
            &[VERSION, self.data.get(), self.parity, self.index],
            &self.block.get().to_be_bytes(),
            &self.size.to_be_bytes(),
            &self.md5,
            &[0; 20],
        ];
        let bytes = fields.iter().flat_map(|field| field.iter());
        for (to, from) in out.iter_mut().zip(bytes) {
            *to = *from;
        }
        if let Some((body, crc)) = out.split_last_chunk_mut() {
            *crc = crc32c(body).to_be_bytes();
        }
        out
    }

    /// Reads and checks a footer.
    ///
    /// # Errors
    ///
    /// Fails if the bytes are damaged, or describe something no blob can be.
    pub fn decode(bytes: &[u8; FOOTER]) -> Result<Self, Corrupt> {
        let (body, crc) = bytes.split_last_chunk::<CRC>().ok_or(Corrupt)?;
        if crc32c(body) != u32::from_be_bytes(*crc) {
            return Err(Corrupt);
        }
        let (magic, rest) = body.split_first_chunk::<4>().ok_or(Corrupt)?;
        let (&[version, data, parity, index], rest) = rest.split_first_chunk().ok_or(Corrupt)?;
        let (block, rest) = rest.split_first_chunk().ok_or(Corrupt)?;
        let (size, rest) = rest.split_first_chunk().ok_or(Corrupt)?;
        let (md5, _) = rest.split_first_chunk().ok_or(Corrupt)?;
        if *magic != MAGIC || version != VERSION {
            return Err(Corrupt);
        }
        // Go reads the lengths as signed numbers.
        let positive = |n: &[u8; 8]| u64::try_from(i64::from_be_bytes(*n)).map_err(|_| Corrupt);
        let footer = Self {
            data: NonZeroU8::new(data).ok_or(Corrupt)?,
            parity,
            index,
            block: NonZeroU64::new(positive(block)?).ok_or(Corrupt)?,
            size: positive(size)?,
            md5: *md5,
        };
        if u16::from(index) >= footer.shards() {
            return Err(Corrupt);
        }
        Ok(footer)
    }
}

fn div_ceil(n: u64, by: NonZeroU64) -> u64 {
    // Only n / 1 is that large, and has no remainder.
    (n / by).saturating_add(u64::from(n % by != 0))
}

/// The last bytes of a file that goes past in pieces, for the footer. Saves
/// reading them back.
#[derive(Clone, Copy, Debug)]
pub struct Tail {
    last: [u8; FOOTER],
    len: u64,
}

impl Default for Tail {
    fn default() -> Self {
        Self::new()
    }
}

impl Tail {
    /// Before the first piece.
    #[must_use]
    pub const fn new() -> Self {
        Self { last: [0; FOOTER], len: 0 }
    }

    /// Looks at the next piece.
    pub fn push(&mut self, piece: &[u8]) {
        self.len = self.len.saturating_add(piece.len() as u64);
        if let Some(last) = piece.last_chunk() {
            self.last = *last;
        } else {
            self.last.rotate_left(piece.len() % FOOTER);
            for (to, from) in self.last.iter_mut().rev().zip(piece.iter().rev()) {
                *to = *from;
            }
        }
    }

    /// How long the file is so far.
    #[must_use]
    pub fn file_size(&self) -> u64 {
        self.len
    }

    /// The footer, if the pieces were all of shard `index` of some blob.
    ///
    /// # Errors
    ///
    /// Fails if the footer is damaged or missing, belongs to another shard, or
    /// to a file of another length.
    pub fn footer(&self, index: u8) -> Result<Footer, Corrupt> {
        if self.len < FOOTER as u64 {
            return Err(Corrupt);
        }
        let footer = Footer::decode(&self.last)?;
        if footer.index != index || footer.file_size() != Some(self.len) {
            return Err(Corrupt);
        }
        Ok(footer)
    }
}
