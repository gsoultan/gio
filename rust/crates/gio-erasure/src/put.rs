use std::io::ErrorKind;
use std::num::NonZeroU64;

use gio_crypto::{Md5, crc32c};
use gio_format::{CRC, FOOTER, Footer};
use gio_gf::Coder;
use gio_types::{BlobId, BlobInfo, Error};

use crate::each::each;
use crate::engine::order;
use crate::{Cluster, Engine, Sink, Source, Transport};

/// Buffers up to this size grow as they are filled. Larger ones get the size
/// they will need at once.
const GROW: usize = 64 << 10;

/// One shard of a blob that is being stored.
pub(crate) enum Slot<S> {
    /// Nothing was sent yet.
    Waiting,
    Open(S),
    Stored,
    Failed,
}

/// The blob as it arrives.
struct Input<'a, S> {
    source: &'a mut S,
    /// What was read last, and how much of it was used.
    piece: Vec<u8>,
    used: usize,
    ended: bool,
    md5: Md5,
    size: u64,
}

impl<S: Source> Input<'_, S> {
    /// Fills a block that holds `filled` bytes up to `block` bytes, `part` in
    /// each shard after room for its checksum. Returns how many it holds then.
    /// After that it is known whether more follow: `ended` says so.
    async fn fill(
        &mut self,
        mut filled: usize,
        block: usize,
        part: usize,
        shards: &mut [Vec<u8>],
    ) -> Result<usize, Error> {
        if filled == 0 {
            for shard in &mut *shards {
                shard.clear();
                shard.extend_from_slice(&[0; CRC]);
            }
        }
        loop {
            if self.used >= self.piece.len() {
                self.piece.clear();
                self.used = 0;
                if self.ended || self.source.read(&mut self.piece).await? == 0 {
                    self.ended = true;
                    return Ok(filled);
                }
            }
            if filled >= block {
                return Ok(filled);
            }
            let number = filled.checked_div(part).unwrap_or(0);
            let shard = shards.get_mut(number).ok_or(Error::Corrupt)?;
            let room = part.saturating_sub(shard.len().saturating_sub(CRC)).min(block.saturating_sub(filled));
            let rest = self.piece.get(self.used..).unwrap_or_default();
            let some = rest.get(..room).unwrap_or(rest);
            grow(shard, some.len(), part);
            shard.extend_from_slice(some);
            filled = filled.saturating_add(some.len());
            self.used = self.used.saturating_add(some.len());
            self.size = self.size.saturating_add(some.len() as u64);
        }
    }
}

/// Makes room for `more` bytes in the buffer of a shard of `part` bytes.
fn grow(shard: &mut Vec<u8>, more: usize, part: usize) {
    let need = shard.len().saturating_add(more);
    if need > shard.capacity() && need > GROW {
        let full = part.saturating_add(CRC).saturating_add(FOOTER).max(need);
        shard.reserve_exact(full.saturating_sub(shard.len()));
    }
}

/// Moves the bytes of a block of `len` bytes, of which every shard holds up to
/// `part`, so that each of the first `data` shards holds `size`, and fills the
/// last with zeros.
fn reshape(shards: &mut [Vec<u8>], data: usize, len: usize, part: usize, size: usize) -> Option<()> {
    let filled = size.checked_add(CRC)?;
    if data == 1 {
        let (first, rest) = shards.split_first_mut()?;
        for shard in rest {
            let more = shard.get(CRC..)?;
            grow(first, more.len(), size);
            first.extend_from_slice(more);
        }
        return Some(());
    }
    // From the last, because every shard needs bytes of those before it, and
    // `size` is at most `part`.
    for number in (0..data).rev() {
        let start = number.checked_mul(size)?;
        let end = start.checked_add(size)?.min(len).max(start);
        let (before, from) = shards.split_at_mut_checked(number)?;
        let shard = from.first_mut()?;
        // What it holds already moves behind what comes from the others.
        let own = number.checked_mul(part)?;
        let kept = own.clamp(start, end);
        let held = CRC.checked_add(end.saturating_sub(own))?;
        let held = CRC..held.min(shard.len());
        grow(shard, filled.saturating_sub(shard.len()), size);
        if shard.len() < filled {
            shard.resize(filled, 0);
        }
        let to = CRC.checked_add(kept.checked_sub(start)?)?;
        let zeros = to.checked_add(held.len())?;
        shard.copy_within(held, to);
        // Never more than two others.
        let mut at = start;
        while at < kept {
            let other = at.checked_div(part)?;
            let skip = at.checked_rem(part)?;
            let count = part.checked_sub(skip)?.min(kept.checked_sub(at)?);
            let from = CRC.checked_add(skip)?;
            let from = before.get(other)?.get(from..from.checked_add(count)?)?;
            let to = CRC.checked_add(at.checked_sub(start)?)?;
            shard.get_mut(to..to.checked_add(count)?)?.copy_from_slice(from);
            at = at.checked_add(count)?;
        }
        shard.truncate(filled);
        shard.get_mut(zeros..)?.fill(0);
    }
    Some(())
}

/// Makes the parity shards and the checksums of a block.
fn encode(shards: &mut [Vec<u8>], data: usize, coder: Option<&Coder>) -> Option<()> {
    if let Some(coder) = coder {
        let filled = shards.first()?.len();
        for shard in shards.get_mut(data..)? {
            // The coder overwrites what is there.
            grow(shard, filled.saturating_sub(shard.len()), filled);
            shard.resize(filled, 0);
        }
        coder.encode(shards, CRC).ok()?;
    }
    for shard in shards.iter_mut().take(if coder.is_some() { usize::MAX } else { data }) {
        let (crc, bytes) = shard.split_first_chunk_mut()?;
        *crc = crc32c(bytes).to_be_bytes();
    }
    if coder.is_none() {
        copy_first(shards, data);
    }
    Some(())
}

/// Makes every shard after the first `data` a copy of the first.
fn copy_first(shards: &mut [Vec<u8>], data: usize) {
    if let Some((first, rest)) = shards.split_first_mut() {
        for shard in rest.iter_mut().skip(data.saturating_sub(1)) {
            shard.clear();
            grow(shard, first.len(), first.len());
            shard.extend_from_slice(first);
        }
    }
}

/// Writes a piece of a shard to its node, which `start` starts to store it on if
/// there is no `sink` yet. After the last piece there is none any more.
pub(crate) async fn send<S: Sink>(
    sink: &mut Option<S>,
    start: impl AsyncFn() -> Result<S, Error>,
    piece: &mut Vec<u8>,
    last: bool,
) -> Result<(), Error> {
    let mut again = sink.is_none();
    loop {
        let sent = async {
            let mut open = match sink.take() {
                Some(open) => open,
                None => start().await?,
            };
            open.write(piece).await?;
            if last { open.commit().await.map(|()| None) } else { Ok(Some(open)) }
        };
        match sent.await {
            // All of the shard so far is still here.
            Err(Error::Io(ErrorKind::ConnectionAborted)) if again => again = false,
            result => return result.map(|open| *sink = open),
        }
    }
}

impl<T: Transport> Engine<T> {
    /// Stores everything `source` returns as `blob`. Nobody sees the blob before
    /// this returns. If it is dropped before that, some shards may stay behind,
    /// which whoever looks for shards without a blob removes.
    ///
    /// # Errors
    ///
    /// Fails if the source does, or with [`Error::NoQuorum`] if too few nodes
    /// store their shard. Nothing is stored then.
    pub async fn put(&self, blob: BlobId, source: &mut impl Source) -> Result<BlobInfo, Error> {
        let core = &*self.0;
        let cluster = self.cluster();
        let mut buffers = core.buffers();
        let nodes = order(&cluster, blob, &mut buffers.order);
        if nodes == 0 {
            return Err(Error::NoQuorum);
        }
        let piece = std::mem::take(&mut buffers.piece);
        let mut input = Input { source, piece, used: 0, ended: false, md5: Md5::new(), size: 0 };
        input.piece.clear();
        let result = self.store(&cluster, blob, &mut input, &mut buffers).await;
        buffers.piece = input.piece;
        result
    }

    async fn store(
        &self,
        cluster: &Cluster<T::Node>,
        blob: BlobId,
        input: &mut Input<'_, impl Source>,
        buffers: &mut crate::buffers::Buffers<T>,
    ) -> Result<BlobInfo, Error> {
        let core = &*self.0;
        let options = core.options;
        let nodes = buffers.order.len();
        let mut layout = cluster.layout.on(nodes, false);
        // The first block is filled as if the blob were large.
        let part = options.block.div_ceil(layout.data.get().into());
        let most = layout.shards().max(cluster.layout.on(nodes, true).shards());
        if buffers.shards.len() < most {
            buffers.shards.resize_with(most, Vec::new);
        }
        let mut first = true;
        // A small blob needs so little memory that it does not wait for any.
        let mut permit = None;
        loop {
            let filling = buffers.shards.get_mut(..layout.data.get().into()).ok_or(Error::Corrupt)?;
            let mut len = 0;
            if first {
                len = input.fill(0, options.small, part, filling).await?;
            }
            if !input.ended {
                if permit.is_none() {
                    permit = Some(core.may_write().await?);
                }
                len = input.fill(len, options.block, part, filling).await?;
            }
            core.hasher.update(&mut input.md5, filling, CRC).await;
            let last = input.ended;
            if first {
                let split = usize::from(layout.data.get());
                if last && len <= options.small {
                    layout = cluster.layout.on(nodes, true);
                    let shards = buffers.shards.get_mut(..split).ok_or(Error::Corrupt)?;
                    reshape(shards, 1, len, part, len).ok_or(Error::Corrupt)?;
                }
                buffers.sinks.clear();
                buffers.sinks.resize_with(layout.shards(), || Slot::Waiting);
            }
            let data = usize::from(layout.data.get());
            let shards = buffers.shards.get_mut(..layout.shards()).ok_or(Error::Corrupt)?;
            if len > 0 {
                if data > 1 {
                    reshape(shards, data, len, part, len.div_ceil(data)).ok_or(Error::Corrupt)?;
                }
                encode(shards, data, core.coder(layout)?.as_deref()).ok_or(Error::Corrupt)?;
            } else {
                shards.iter_mut().for_each(Vec::clear);
            }
            let mut length = None;
            let mut footer = Footer {
                data: layout.data,
                parity: layout.parity,
                index: 0,
                block: NonZeroU64::new(options.block as u64).unwrap_or(NonZeroU64::MIN),
                size: input.size,
                md5: [0; 16],
            };
            if last {
                footer.md5 = input.md5.finish();
                length = footer.file_size().filter(|_| first);
                for (index, shard) in (0..=u8::MAX).zip(&mut *shards) {
                    footer.index = index;
                    shard.extend_from_slice(&footer.encode());
                }
            }
            let targets = buffers.order.iter().cycle();
            let targets = targets.map(|(_, number)| cluster.members.get(*number));
            let work = (0..=u8::MAX).zip(targets).zip(&mut *shards).zip(&mut buffers.sinks);
            each(work, |(((index, target), shard), slot)| async move {
                let mut sink = match std::mem::replace(slot, Slot::Failed) {
                    Slot::Waiting => None,
                    Slot::Open(sink) => Some(sink),
                    Slot::Stored | Slot::Failed => return,
                };
                let Some(target) = target else { return };
                let start = || core.transport.put(&target.node, blob, index, length);
                if send(&mut sink, start, shard, last).await.is_ok() {
                    *slot = sink.map_or(Slot::Stored, Slot::Open);
                }
            })
            .await;
            let good = buffers.sinks.iter().filter(|slot| !matches!(slot, Slot::Failed)).count();
            if good < layout.quorum() {
                // Before the last block no node has kept anything.
                buffers.sinks.clear();
                if last {
                    self.delete(blob).await;
                }
                return Err(Error::NoQuorum);
            }
            if last {
                return Ok(BlobInfo { size: input.size, md5: footer.md5 });
            }
            first = false;
        }
    }
}

#[cfg(test)]
mod tests {
    #![allow(clippy::unwrap_used, clippy::arithmetic_side_effects, clippy::indexing_slicing)]
    use super::*;
    use gio_test::prop::check;

    /// What was split for a full block is as if it had been split for a shorter
    /// one.
    #[test]
    fn blocks_are_split_evenly_after_all() {
        check("reshape", 2000, |g| {
            let (data, block) = (1 + g.below(12), 1 + g.size(200));
            let part = block.div_ceil(data);
            let len = 1 + g.below(block);
            let content = gio_test::data::bytes(g.u64(), len);
            let mut shards: Vec<Vec<u8>> = vec![vec![9; CRC]; data];
            for (n, byte) in content.iter().enumerate() {
                shards[n / part].push(*byte);
            }
            // Or for a mirrored one, from the same split.
            let to = if g.below(4) == 0 { 1 } else { data };
            let size = len.div_ceil(to);
            reshape(&mut shards, to, len, part, size).unwrap();
            let mut padded = content.clone();
            padded.resize(size * to, 0);
            for (n, want) in padded.chunks(size).enumerate() {
                assert_eq!(shards[n][CRC..], *want, "shard {n} of {to}, {len} of {block}");
            }
        });
    }
}
