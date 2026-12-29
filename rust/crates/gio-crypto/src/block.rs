//! Cutting a stream into 64-byte blocks, and the padding MD5 and SHA-256 share.

/// Bytes in a block of either hash.
pub(crate) const BLOCK: usize = 64;

/// Holds the bytes that do not fill a block yet.
#[derive(Clone)]
pub(crate) struct Blocks {
    bytes: [u8; BLOCK],
    /// Bytes hashed so far. The low six bits say how much of `bytes` is used.
    total: u64,
}

impl Blocks {
    pub(crate) const fn new() -> Self {
        Self { bytes: [0; BLOCK], total: 0 }
    }

    const fn used(&self) -> usize {
        self.total as usize & 63
    }

    /// How many bytes are missing to fill the block that was started.
    pub(crate) const fn missing(&self) -> usize {
        BLOCK.wrapping_sub(self.used()) & 63
    }

    /// Counts blocks that were hashed without this, while no block was started.
    pub(crate) const fn hashed(&mut self, blocks: usize) {
        self.total = self.total.wrapping_add((blocks as u64).wrapping_mul(BLOCK as u64));
    }

    /// Passes every full block to `compress` and keeps the rest.
    #[inline]
    pub(crate) fn update(&mut self, mut data: &[u8], mut compress: impl FnMut(&[[u8; BLOCK]])) {
        let used = self.used();
        self.total = self.total.wrapping_add(data.len() as u64);
        if used > 0 {
            let free = self.bytes.get_mut(used..).unwrap_or_default();
            let take = free.len().min(data.len());
            let Some((head, rest)) = data.split_at_checked(take) else { return };
            for (to, from) in free.iter_mut().zip(head) {
                *to = *from;
            }
            if take < free.len() {
                return;
            }
            compress(core::slice::from_ref(&self.bytes));
            data = rest;
        }
        let (blocks, rest) = data.as_chunks::<BLOCK>();
        if !blocks.is_empty() {
            compress(blocks);
        }
        for (to, from) in self.bytes.iter_mut().zip(rest) {
            *to = *from;
        }
    }

    /// Passes the last one or two blocks to `compress`: the bytes left, a one
    /// bit, zeros, and the length in bits as `length` writes it.
    #[inline]
    pub(crate) fn finish(&self, length: fn(u64) -> [u8; 8], mut compress: impl FnMut(&[[u8; BLOCK]])) {
        let used = self.used();
        let mut last = [[0; BLOCK]; 2];
        for (to, from) in last.as_flattened_mut().iter_mut().zip(self.bytes.iter().take(used).chain(&[0x80]))
        {
            *to = *from;
        }
        // The one bit and the length take nine bytes.
        let blocks = if used > BLOCK.wrapping_sub(9) { 2 } else { 1 };
        let last = last.get_mut(..blocks).unwrap_or_default();
        if let Some(end) = last.as_flattened_mut().last_chunk_mut::<8>() {
            *end = length(self.total.wrapping_mul(8));
        }
        compress(last);
    }

    /// Overwrites the bytes held.
    pub(crate) fn wipe(&mut self) {
        crate::wipe(&mut self.bytes);
    }
}
