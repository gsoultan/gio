use std::num::NonZeroU8;
use std::rc::Rc;

use gio_crypto::crc32c;
use gio_format::{CRC, FOOTER, Footer};
use gio_types::{BlobId, BlobInfo, Error};
use kinetio::sync::SemaphorePermit;

use crate::buffers::{Buffers, Lent};
use crate::each::each;
use crate::engine::order;
use crate::{Cluster, Engine, Layout, Source, Transport};

/// How much of the end of a shard file is read to find out about a blob that is
/// about to be read. A mirrored blob up to this size is there in one answer.
pub(crate) const TAIL: u64 = 32 << 10;

/// Longer blocks than any engine writes. A footer that says so is damaged.
const MAX_BLOCK: u64 = 64 << 20;

/// Nodes asked one after another for a shard they should have, before all are
/// asked at once what they do have.
const GUESSES: usize = 3;

/// A shard being read.
struct Open<S> {
    source: S,
    /// The block whose bytes come next, and its checksum, which was read with
    /// the block before.
    next: u64,
    crc: [u8; CRC],
    /// The last block that was asked for.
    last: u64,
}

/// Where a shard of a blob is, and what was read of it.
pub(crate) struct Place<S> {
    index: u8,
    member: usize,
    open: Option<Open<S>>,
    failed: bool,
    /// To be read now, up to that block.
    chosen: Option<u64>,
    /// Whether `memory.shard` holds this shard of the current block, checked.
    loaded: bool,
    pub(crate) memory: Memory,
}

pub(crate) struct Memory {
    pub(crate) shard: Vec<u8>,
    /// Bytes that came with the ones before them.
    pub(crate) early: Vec<u8>,
}

/// A shard whose footer was read.
pub(crate) struct Found {
    pub(crate) footer: Footer,
    member: usize,
    index: u8,
}

/// A stored blob, found and ready to be read.
pub struct Blob<T: Transport> {
    engine: Engine<T>,
    cluster: Rc<Cluster<T::Node>>,
    pub(crate) buffers: Lent<T>,
    id: BlobId,
    pub(crate) footer: Footer,
    /// Whether the places are where the shards are, not only where they should
    /// be.
    located: bool,
    /// Whether all of a small blob is in `buffers.piece` already.
    whole: bool,
    /// The place to read a mirrored blob from.
    preferred: usize,
    permit: Option<SemaphorePermit>,
    /// The block whose shards are there, as far as they are wanted.
    current: Option<u64>,
    /// The part still to be returned.
    at: u64,
    end: u64,
}

impl<T: Transport> Engine<T> {
    /// Finds a blob, to read it.
    ///
    /// # Errors
    ///
    /// Fails with [`Error::NotFound`] if no node has any of it. If that may only
    /// seem so, because a node did not answer, it is [`Error::NotEnoughShards`].
    pub async fn open(&self, id: BlobId) -> Result<Blob<T>, Error> {
        self.find(id, TAIL).await
    }

    /// The size and MD5 of a blob.
    ///
    /// # Errors
    ///
    /// As [`Engine::open`].
    pub async fn stat(&self, id: BlobId) -> Result<BlobInfo, Error> {
        Ok(self.find(id, FOOTER as u64).await?.info())
    }

    pub(crate) async fn find(&self, id: BlobId, tail: u64) -> Result<Blob<T>, Error> {
        let cluster = self.cluster();
        let mut buffers = self.0.buffers();
        order(&cluster, id, &mut buffers.order);
        let mut piece = std::mem::take(&mut buffers.piece);
        // A copy on this node is the nearest, then those in the order in which
        // they were placed.
        let own = buffers.order.iter().position(|(_, number)| Some(*number) == cluster.local);
        let guesses = own.into_iter().chain((0..buffers.order.len()).filter(|n| Some(*n) != own));
        let mut found = None;
        for (position, index) in guesses.take(GUESSES).filter_map(|n| Some((n, u8::try_from(n).ok()?))) {
            let Some((_, number)) = buffers.order.get(position) else { break };
            let read = self.footer(&cluster, id, *number, index, tail, &mut piece).await;
            if let Ok(footer) = read {
                found = Some(Found { footer, member: *number, index });
                break;
            }
        }
        buffers.piece = piece;
        let located = found.is_none();
        let found = match found {
            Some(found) => found,
            None => {
                self.0.locate(&cluster, id, &mut buffers).await;
                self.search(&cluster, id, tail, &mut buffers).await?
            }
        };
        Ok(self.blob(cluster, buffers, id, found, located))
    }

    /// Reads the footer of a blob from any of the shards in `buffers.found`.
    pub(crate) async fn search(
        &self,
        cluster: &Cluster<T::Node>,
        id: BlobId,
        tail: u64,
        buffers: &mut Lent<T>,
    ) -> Result<Found, Error> {
        let mut piece = std::mem::take(&mut buffers.piece);
        let mut result = Err(Error::NotFound);
        'search: for (member, indexes) in buffers.found.iter().enumerate() {
            let Some(indexes) = indexes else {
                // It may have the blob.
                result = Err(Error::NotEnoughShards);
                continue;
            };
            for index in indexes.iter() {
                if let Ok(footer) = self.footer(cluster, id, member, index, tail, &mut piece).await {
                    result = Ok(Found { footer, member, index });
                    break 'search;
                }
                result = Err(Error::NotEnoughShards);
            }
        }
        buffers.piece = piece;
        result
    }

    /// The blob that was found. Unless `located`, its shards are taken to be
    /// where they should be.
    pub(crate) fn blob(
        &self,
        cluster: Rc<Cluster<T::Node>>,
        buffers: Lent<T>,
        id: BlobId,
        found: Found,
        located: bool,
    ) -> Blob<T> {
        let Found { footer, member, index } = found;
        let mut blob = Blob {
            engine: self.clone(),
            cluster,
            buffers,
            id,
            footer,
            located,
            whole: false,
            preferred: 0,
            permit: None,
            current: None,
            at: 0,
            end: footer.size,
        };
        blob.whole = blob.is_whole();
        if !blob.whole {
            blob.fill_places();
            let first = blob.buffers.places.iter().position(|p| p.index == index && p.member == member);
            blob.preferred = first.unwrap_or(0);
        }
        blob
    }

    /// Reads the footer of a shard, and what is in front of it up to `tail`
    /// bytes in all, which stay in `piece`.
    async fn footer(
        &self,
        cluster: &Cluster<T::Node>,
        id: BlobId,
        number: usize,
        index: u8,
        tail: u64,
        piece: &mut Vec<u8>,
    ) -> Result<Footer, Error> {
        let member = cluster.members.get(number).ok_or(Error::NotFound)?;
        let size = self.0.transport.tail(&member.node, id, index, tail, piece).await?;
        let footer = Footer::decode(piece.last_chunk().ok_or(Error::Corrupt)?)?;
        let sound = footer.index == index && footer.file_size() == Some(size);
        if sound && footer.block.get() <= MAX_BLOCK { Ok(footer) } else { Err(Error::Corrupt) }
    }
}

impl<T: Transport> Blob<T> {
    /// The blob's size and MD5.
    #[must_use]
    pub fn info(&self) -> BlobInfo {
        BlobInfo { size: self.footer.size, md5: self.footer.md5 }
    }

    /// Has [`Blob::next`] return the bytes from `start` up to `end`, or to the
    /// end of the blob if that comes first. Without a call it is all of them.
    pub fn select(&mut self, start: u64, end: u64) {
        self.end = end.min(self.footer.size);
        self.at = start;
    }

    /// The next bytes, at most a shard of a block; nothing after the last. Shards
    /// that are missing or damaged are made up for by others.
    ///
    /// # Errors
    ///
    /// Fails with [`Error::NotEnoughShards`] if too many are.
    pub async fn next(&mut self) -> Result<Option<&mut Vec<u8>>, Error> {
        if self.at >= self.end {
            return Ok(None);
        }
        if self.whole {
            let start = std::mem::replace(&mut self.at, self.end);
            cut(&mut self.buffers.piece, CRC as u64, start, self.end);
            return Ok(Some(&mut self.buffers.piece));
        }
        if self.permit.is_none() {
            self.permit = Some(self.engine.0.may_read().await?);
        }
        let full = self.footer.block;
        let block = self.at / full;
        let size = self.footer.shard_len(block);
        self.load(block, size, false).await?;
        // Which shard, and which part of it.
        let within = self.at % full;
        let index = within.checked_div(size).and_then(|n| u8::try_from(n).ok()).ok_or(Error::Corrupt)?;
        let start = within.checked_rem(size).unwrap_or(0);
        let left = self.end.saturating_sub(self.at).min(full.get().saturating_sub(within));
        let end = start.saturating_add(left).min(size);
        self.at = self.at.saturating_add(end.saturating_sub(start));

        let any = self.is_mirrored();
        let buffers = &mut *self.buffers;
        let mut places = buffers.places.iter_mut();
        let shard = match places.find(|place| place.loaded && (any || place.index == index)) {
            Some(place) => &mut place.memory.shard,
            None => buffers.shards.get_mut(usize::from(index)).ok_or(Error::NotEnoughShards)?,
        };
        cut(shard, 0, start, end);
        Ok(Some(shard))
    }

    /// Whether all of it has been read already.
    pub(crate) fn is_read(&self) -> bool {
        self.whole
    }

    fn is_mirrored(&self) -> bool {
        self.footer.data == NonZeroU8::MIN
    }

    /// Whether `buffers.piece` holds a whole shard file, of a mirrored blob of
    /// one block at most, that is not damaged.
    fn is_whole(&self) -> bool {
        let (footer, file) = (&self.footer, &self.buffers.piece);
        if footer.size == 0 {
            return true;
        }
        let single = self.is_mirrored() && footer.blocks() == 1;
        let size = usize::try_from(footer.size).unwrap_or(usize::MAX);
        single
            && footer.file_size() == Some(file.len() as u64)
            && file.split_first_chunk().is_some_and(|(crc, rest)| {
                rest.get(..size).is_some_and(|bytes| crc32c(bytes).to_be_bytes() == *crc)
            })
    }

    /// Lists where the shards are, or should be.
    fn fill_places(&mut self) {
        let buffers = &mut *self.buffers;
        buffers.release();
        let mut add = |index, member| {
            let memory = Buffers::<T>::memory(&mut buffers.shards, &mut buffers.spare);
            let place =
                Place { index, member, open: None, failed: false, chosen: None, loaded: false, memory };
            buffers.places.push(place);
        };
        let shards = self.footer.shards();
        if self.located {
            for (member, indexes) in buffers.found.iter().enumerate() {
                for index in indexes.iter().flat_map(|indexes| indexes.iter()) {
                    if u16::from(index) < shards {
                        add(index, member);
                    }
                }
            }
        } else {
            let members = buffers.order.iter().map(|(_, number)| *number).cycle();
            for (index, member) in (0..=u8::MAX).zip(members).take(shards.into()) {
                add(index, member);
            }
        }
        self.preferred = 0;
    }

    /// Reads and checks the shards of a block that are wanted, or computes them
    /// from others. Those are the ones with bytes of the selected part, or `all`,
    /// also where the blob has ended and they are nothing but zeros.
    async fn load(&mut self, block: u64, size: u64, all: bool) -> Result<(), Error> {
        if self.current == Some(block) {
            return Ok(());
        }
        self.current = None;
        for place in &mut self.buffers.places {
            place.loaded = false;
        }
        let footer = self.footer;
        let data = footer.data.get();
        // The shard that holds byte `at` of this block or a later one.
        let holder = |at: u64| {
            let size = footer.shard_len(at / footer.block);
            let index = (at % footer.block).checked_div(size).unwrap_or(0);
            u8::try_from(index).unwrap_or(u8::MAX).min(data.saturating_sub(1))
        };
        let end = self.end.saturating_sub(1);
        let final_block = end / footer.block;
        let first = holder(self.at);
        let last = if block == final_block && !all { holder(end) } else { data.saturating_sub(1) };
        // How far a shard is wanted. The last block may not need all of them.
        let until = |index| {
            if all || index <= holder(end) { final_block } else { final_block.saturating_sub(1).max(block) }
        };
        loop {
            let places = &mut self.buffers.places;
            let has =
                |places: &[Place<T::Source>], index| places.iter().any(|p| p.loaded && p.index == index);
            let loaded = places.iter().filter(|place| place.loaded).count();
            if loaded >= data.into() || (first..=last).all(|index| has(places, index)) {
                break;
            }
            let lives = |place: &Place<T::Source>| !place.failed && !place.loaded;
            let mut enough = true;
            if data == 1 {
                let preferred =
                    places.get(self.preferred).filter(|place| lives(place)).map(|_| self.preferred);
                let any = preferred.or_else(|| places.iter().position(lives));
                match any.and_then(|n| Some((n, places.get_mut(n)?))) {
                    Some((n, place)) => {
                        self.preferred = n;
                        place.chosen = Some(final_block);
                    }
                    None => enough = false,
                }
            } else if (first..=last).all(|index| places.iter().any(|p| p.index == index && !p.failed)) {
                for index in first..=last {
                    if !has(places, index)
                        && let Some(place) = places.iter_mut().find(|p| p.index == index && lives(p))
                    {
                        place.chosen = Some(until(index));
                    }
                }
            } else {
                // Any will do, but those with data need no computing.
                let mut missing = usize::from(data).saturating_sub(loaded);
                for index in 0..=u8::MAX {
                    if missing == 0 {
                        break;
                    }
                    if !has(places, index)
                        && let Some(place) = places.iter_mut().find(|p| p.index == index && lives(p))
                    {
                        place.chosen = Some(final_block);
                        missing = missing.saturating_sub(1);
                    }
                }
                enough = missing == 0;
            }
            if !enough {
                if self.located {
                    return Err(Error::NotEnoughShards);
                }
                // They may have moved.
                self.located = true;
                self.engine.0.locate(&self.cluster, self.id, &mut self.buffers).await;
                self.fill_places();
                continue;
            }
            let (transport, members) = (&self.engine.0.transport, &self.cluster.members);
            let (footer, id) = (&footer, self.id);
            let chosen = places.iter_mut().filter_map(|place| Some((place.chosen.take()?, place)));
            each(chosen, |(until, place)| async move {
                let read = async {
                    let member = members.get(place.member).ok_or(Error::NotFound)?;
                    place.read(transport, &member.node, id, footer, block, until).await
                };
                place.loaded = read.await.is_ok();
                if !place.loaded {
                    (place.failed, place.open) = (true, None);
                }
            })
            .await;
        }
        self.compute(first, last, size)?;
        self.current = Some(block);
        Ok(())
    }

    /// Computes the shards from `first` to `last` that were not read.
    fn compute(&mut self, first: u8, last: u8, size: u64) -> Result<(), Error> {
        let buffers = &mut *self.buffers;
        let data = self.footer.data;
        let loaded = || buffers.places.iter().filter(|place| place.loaded).take(data.get().into());
        if data.get() == 1 || (first..=last).all(|index| loaded().any(|place| place.index == index)) {
            return Ok(());
        }
        let layout = Layout { data, parity: self.footer.parity };
        let coder = self.engine.0.coder(layout)?.ok_or(Error::NotEnoughShards)?;
        let decoder = &mut buffers.decoder;
        decoder.prepare(&coder, loaded().map(|place| place.index)).map_err(|_| Error::NotEnoughShards)?;
        if buffers.shards.len() < data.get().into() {
            buffers.shards.resize_with(data.get().into(), Vec::new);
        }
        for index in first..=last {
            if loaded().any(|place| place.index == index) {
                continue;
            }
            let out = buffers.shards.get_mut(usize::from(index)).ok_or(Error::NotEnoughShards)?;
            let size = usize::try_from(size).map_err(|_| Error::Corrupt)?;
            reserve(out, size);
            out.resize(size, 0);
            let sources = loaded().map(|place| &place.memory.shard[..]);
            decoder.shard(index, sources, out).map_err(|_| Error::Corrupt)?;
        }
        Ok(())
    }
}

/// What a repair needs besides.
impl<T: Transport> Blob<T> {
    /// Gets ready the whole of a block, for [`Blob::write_shard`].
    pub(crate) async fn load_block(&mut self, block: u64) -> Result<(), Error> {
        if self.whole {
            return Ok(());
        }
        (self.at, self.end) = (block.saturating_mul(self.footer.block.get()), self.footer.size);
        self.load(block, self.footer.shard_len(block), true).await
    }

    /// Appends shard `index` of that block to `out`, with its checksum, whether
    /// the cluster has that shard or not.
    pub(crate) fn write_shard(&self, block: u64, index: u8, out: &mut Vec<u8>) -> Result<(), Error> {
        let buffers = &*self.buffers;
        if self.whole {
            let end = buffers.piece.len().saturating_sub(FOOTER);
            out.extend_from_slice(buffers.piece.get(..end).unwrap_or_default());
            return Ok(());
        }
        let any = self.is_mirrored();
        let shard = |index| {
            let read = buffers.places.iter().find(|place| place.loaded && (any || place.index == index));
            match read {
                Some(place) => Some(&place.memory.shard),
                None => buffers.shards.get(usize::from(index)),
            }
        };
        let data = self.footer.data;
        let start = out.len().saturating_add(CRC);
        out.extend_from_slice(&[0; CRC]);
        match index.checked_sub(data.get()).filter(|_| !any) {
            None => out.extend_from_slice(shard(index).ok_or(Error::NotEnoughShards)?),
            Some(number) => {
                let layout = Layout { data, parity: self.footer.parity };
                let coder = self.engine.0.coder(layout)?.ok_or(Error::Corrupt)?;
                let size = usize::try_from(self.footer.shard_len(block)).map_err(|_| Error::Corrupt)?;
                out.resize(start.saturating_add(size), 0);
                let sources = (0..data.get()).map(|index| shard(index).map_or(&[][..], |shard| &shard[..]));
                let to = out.get_mut(start..).ok_or(Error::Corrupt)?;
                coder.parity_shard(number, sources, to).map_err(|_| Error::Corrupt)?;
            }
        }
        let crc = crc32c(out.get(start..).unwrap_or_default()).to_be_bytes();
        let to = out.get_mut(start.saturating_sub(CRC)..start).ok_or(Error::Corrupt)?;
        to.copy_from_slice(&crc);
        Ok(())
    }
}

impl<S: Source> Place<S> {
    /// Reads this shard of a block into memory and checks it. If it has to be
    /// opened for that, then up to block `until`.
    async fn read<T: Transport<Source = S>>(
        &mut self,
        transport: &T,
        node: &T::Node,
        id: BlobId,
        footer: &Footer,
        block: u64,
        until: u64,
    ) -> Result<(), Error> {
        let Memory { shard, early } = &mut self.memory;
        let open = match &mut self.open {
            Some(open) if open.next == block && block <= open.last => open,
            open => {
                *open = None;
                let start = footer.chunk_offset(block).ok_or(Error::Corrupt)?;
                let end = footer.chunk_offset(until).and_then(|at| at.checked_add(CRC as u64));
                let end = end.and_then(|at| at.checked_add(footer.shard_len(until))).ok_or(Error::Corrupt)?;
                let length = end.saturating_sub(start);
                let mut source = transport.get(node, id, self.index, start, length).await?;
                early.clear();
                early.reserve_exact(CRC);
                while early.len() < CRC {
                    if source.read(early).await? == 0 {
                        return Err(Error::Corrupt);
                    }
                }
                let crc = *early.first_chunk().ok_or(Error::Corrupt)?;
                early.drain(..CRC);
                open.insert(Open { source, next: block, crc, last: until })
            }
        };
        let size = usize::try_from(footer.shard_len(block)).map_err(|_| Error::Corrupt)?;
        // With the checksum of the next, so that every read is a large one and
        // the bytes land where they stay.
        let more = block < open.last;
        let need = if more { size.saturating_add(CRC) } else { size };
        shard.clear();
        // As much as a shard needs that is being stored, which uses the same
        // memory.
        reserve(shard, size.saturating_add(CRC).saturating_add(FOOTER));
        shard.append(early);
        while shard.len() < need {
            if open.source.read(shard).await? == 0 {
                return Err(Error::Corrupt);
            }
        }
        early.extend_from_slice(shard.get(need..).unwrap_or_default());
        shard.truncate(need);
        let want = open.crc;
        if more {
            open.crc = *shard.last_chunk().ok_or(Error::Corrupt)?;
            shard.truncate(size);
        }
        open.next = block.saturating_add(1);
        if crc32c(shard).to_be_bytes() == want { Ok(()) } else { Err(Error::Corrupt) }
    }
}

/// Makes room for `size` bytes in an empty buffer, and no more: a source fills
/// all the room there is.
fn reserve(buffer: &mut Vec<u8>, size: usize) {
    buffer.reserve_exact(size.saturating_sub(buffer.len()));
}

/// Leaves in `bytes` only those from `start` to `end`, after `skip` others.
fn cut(bytes: &mut Vec<u8>, skip: u64, start: u64, end: u64) {
    let place = |at: u64| usize::try_from(at.saturating_add(skip)).unwrap_or(usize::MAX);
    bytes.truncate(place(end));
    let from = place(start).min(bytes.len());
    bytes.drain(..from);
}
