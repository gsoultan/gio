use gio_format::{Footer, Indexes, Verifier};
use gio_types::{BlobId, Error};

use crate::buffers::Buffers;
use crate::each::each;
use crate::engine::order;
use crate::get::{Blob, TAIL};
use crate::put::send;
use crate::{Cluster, Engine, Layout, Sink, Source, Transport};

/// How much of a shard file is copied at a time.
const PIECE: usize = 256 << 10;

/// What repairing a blob took.
#[derive(Clone, Copy, Debug, Default, PartialEq, Eq)]
pub struct Repair {
    /// Shards copied from another node to the one they belong on.
    pub copied: u64,
    /// Shards computed from others.
    pub rebuilt: u64,
    /// Shards removed from nodes they do not belong on.
    pub removed: u64,
}

/// A shard that is stored anew.
struct New<S> {
    index: u8,
    sink: Option<S>,
    piece: Vec<u8>,
    result: Result<(), Error>,
}

impl<T: Transport> Engine<T> {
    /// Sees to it that every shard of a blob is on the node where it belongs, and
    /// only there. One that is elsewhere is copied, and one that is lost or
    /// damaged is computed from others. Shards that belong on a node that does
    /// not answer have to wait, and then nothing is removed either, so that this
    /// never makes a blob less safe.
    ///
    /// `pace` is called with the number of bytes that are about to be moved, and
    /// may take its time.
    ///
    /// # Errors
    ///
    /// Fails with [`Error::NotFound`] if no node has any of the blob, with
    /// [`Error::NotEnoughShards`] if too little is left of it or nodes that may
    /// have more do not answer, and if a shard cannot be stored. What was done
    /// before that is returned in any case.
    pub async fn repair(&self, blob: BlobId, pace: &impl AsyncFn(u64)) -> (Repair, Result<(), Error>) {
        let mut done = Repair::default();
        let result = self.put_right(blob, pace, &mut done).await;
        (done, result)
    }

    async fn put_right(&self, id: BlobId, pace: &impl AsyncFn(u64), done: &mut Repair) -> Result<(), Error> {
        let core = &*self.0;
        let cluster = self.cluster();
        let mut buffers = core.buffers();
        if order(&cluster, id, &mut buffers.order) == 0 {
            return Err(Error::NoQuorum);
        }
        core.locate(&cluster, id, &mut buffers).await;
        let found = self.search(&cluster, id, TAIL, &mut buffers).await?;
        let footer = found.footer;
        let mut blob = self.blob(cluster.clone(), buffers, id, found, true);

        // It needs about as much memory as storing the blob.
        let permit = if blob.is_read() { None } else { Some(core.may_write().await?) };
        let mut wanted = Indexes::default();
        // How many of those some other node has.
        let mut elsewhere = 0u64;
        let mut piece = Vec::new();
        for (index, target) in targets(&footer, &blob.buffers) {
            let Some(Some(has)) = blob.buffers.found.get(target) else { continue };
            if has.contains(index) {
                continue;
            }
            let holders = blob.buffers.found.iter().enumerate();
            let mut holders = holders.filter(|(_, has)| has.is_some_and(|has| has.contains(index)));
            if blob.is_read() {
                // No other node has to be asked for it.
                elsewhere = elsewhere.saturating_add(holders.next().is_some().into());
                wanted.insert(index);
                continue;
            }
            let mut copied = false;
            while !copied && let Some((holder, _)) = holders.next() {
                let footer = Footer { index, ..footer };
                let copy = self.copy(&cluster, (holder, target), id, footer, &mut piece, pace);
                copied = copy.await.is_ok();
            }
            if copied {
                done.copied = done.copied.saturating_add(1);
            } else {
                wanted.insert(index);
            }
        }
        drop(piece);
        if !wanted.is_empty() {
            self.rebuild(&cluster, id, &mut blob, wanted, pace).await?;
            let stored = wanted.iter().count() as u64;
            done.copied = done.copied.saturating_add(elsewhere);
            done.rebuilt = done.rebuilt.saturating_add(stored.saturating_sub(elsewhere));
        }
        drop(permit);
        self.tidy(&cluster, id, &mut blob, done).await;
        Ok(())
    }

    /// Copies a shard file from one node to another, and checks it on the way.
    async fn copy(
        &self,
        cluster: &Cluster<T::Node>,
        (from, to): (usize, usize),
        id: BlobId,
        footer: Footer,
        piece: &mut Vec<u8>,
        pace: &impl AsyncFn(u64),
    ) -> Result<(), Error> {
        let transport = &self.0.transport;
        let from = cluster.members.get(from).ok_or(Error::NotFound)?;
        let to = cluster.members.get(to).ok_or(Error::NotFound)?;
        let size = footer.file_size().ok_or(Error::Corrupt)?;
        let mut source = transport.get(&from.node, id, footer.index, 0, size).await?;
        let mut sink = transport.put(&to.node, id, footer.index, Some(size)).await?;
        let mut verifier = Verifier::new(footer);
        piece.reserve_exact(PIECE);
        loop {
            piece.clear();
            while piece.len() < PIECE && source.read(piece).await? > 0 {}
            if piece.is_empty() {
                break;
            }
            verifier.push(piece)?;
            pace((piece.len() as u64).saturating_mul(2)).await;
            sink.write(piece).await?;
        }
        verifier.finish()?;
        sink.commit().await
    }

    /// Computes the shards `wanted` from the others and stores them on the nodes
    /// where they belong.
    async fn rebuild(
        &self,
        cluster: &Cluster<T::Node>,
        id: BlobId,
        blob: &mut Blob<T>,
        wanted: Indexes,
        pace: &impl AsyncFn(u64),
    ) -> Result<(), Error> {
        let transport = &self.0.transport;
        let footer = blob.footer;
        let length = footer.file_size();
        let blocks = footer.blocks();
        let new = |index| New { index, sink: None, piece: Vec::new(), result: Ok(()) };
        let mut news: Vec<New<T::Sink>> = wanted.iter().map(new).collect();
        let shards = u64::from(footer.data.get()).saturating_add(news.len() as u64);
        let mut block = 0u64;
        loop {
            let next = block.saturating_add(1);
            let last = next >= blocks;
            if block < blocks {
                pace(footer.shard_len(block).saturating_mul(shards)).await;
                blob.load_block(block).await?;
            }
            for new in &mut news {
                new.piece.clear();
                if block < blocks {
                    blob.write_shard(block, new.index, &mut new.piece)?;
                }
                if last {
                    new.piece.extend_from_slice(&Footer { index: new.index, ..footer }.encode());
                }
            }
            let order = &blob.buffers.order;
            each(news.iter_mut(), |new| async move {
                let start = async || {
                    let member = target(order, new.index).and_then(|number| cluster.members.get(number));
                    transport.put(&member.ok_or(Error::NoQuorum)?.node, id, new.index, length).await
                };
                new.result = send(&mut new.sink, start, &mut new.piece, last).await;
            })
            .await;
            for new in &news {
                new.result?;
            }
            if last {
                return Ok(());
            }
            block = next;
        }
    }

    /// Removes shards from where they do not belong, once every shard is where it
    /// does. A shard that cannot be removed is no harm, and the next repair tries
    /// again.
    async fn tidy(&self, cluster: &Cluster<T::Node>, id: BlobId, blob: &mut Blob<T>, done: &mut Repair) {
        let footer = blob.footer;
        let strays = |buffers: &Buffers<T>| {
            buffers.found.iter().enumerate().any(|(number, has)| {
                has.iter().flat_map(|has| has.iter()).any(|index| !belongs(&footer, buffers, index, number))
            })
        };
        if !strays(&blob.buffers) {
            return;
        }
        // Some time may have passed, and the nodes say for themselves what they
        // have got.
        self.0.locate(cluster, id, &mut blob.buffers).await;
        let buffers = &*blob.buffers;
        let complete = targets(&footer, buffers).all(|(index, target)| {
            buffers.found.get(target).is_some_and(|has| has.is_some_and(|has| has.contains(index)))
        });
        if !complete {
            return;
        }
        for ((number, has), member) in buffers.found.iter().enumerate().zip(&cluster.members) {
            for index in has.iter().flat_map(|has| has.iter()) {
                if !belongs(&footer, buffers, index, number)
                    && self.0.transport.delete(&member.node, id, Some(index)).await.is_ok()
                {
                    done.removed = done.removed.saturating_add(1);
                }
            }
        }
    }

    /// Stores a blob once more, under a new id, if its layout is not the one that
    /// a new blob of its size gets now. Returns the new id then. The old blob
    /// stays.
    ///
    /// # Errors
    ///
    /// Fails if the blob cannot be read or the new one not be stored.
    pub async fn relayout(&self, blob: BlobId, pace: &impl AsyncFn(u64)) -> Result<Option<BlobId>, Error> {
        let mut old = self.find(blob, TAIL).await?;
        let cluster = self.cluster();
        let nodes = cluster.members.iter().filter(|member| member.active).count();
        let small = old.footer.size <= self.0.options.small as u64;
        let layout = Layout { data: old.footer.data, parity: old.footer.parity };
        if cluster.layout.on(nodes, small) == layout {
            return Ok(None);
        }
        let new = BlobId::random()?;
        let info = self.put(new, &mut Reading { blob: &mut old, pace }).await?;
        if info != old.info() {
            self.delete(new).await;
            return Err(Error::Corrupt);
        }
        Ok(Some(new))
    }
}

/// A blob that is read to be stored again.
struct Reading<'a, T: Transport, P> {
    blob: &'a mut Blob<T>,
    pace: &'a P,
}

impl<T: Transport, P: AsyncFn(u64)> Source for Reading<'_, T, P> {
    async fn read(&mut self, out: &mut Vec<u8>) -> Result<usize, Error> {
        let Some(piece) = self.blob.next().await? else { return Ok(0) };
        out.extend_from_slice(piece);
        let read = piece.len();
        // What it takes to store them is not known here; twice is about right.
        (self.pace)((read as u64).saturating_mul(3)).await;
        Ok(read)
    }
}

/// The node that a shard belongs on.
fn target(order: &[(u64, usize)], index: u8) -> Option<usize> {
    let at = usize::from(index).checked_rem(order.len())?;
    order.get(at).map(|(_, number)| *number)
}

/// Every shard of a blob, with the node it belongs on.
fn targets<T: Transport>(footer: &Footer, buffers: &Buffers<T>) -> impl Iterator<Item = (u8, usize)> {
    let shards = footer.shards().into();
    (0..=u8::MAX).zip(buffers.order.iter().map(|(_, number)| *number).cycle()).take(shards)
}

fn belongs<T: Transport>(footer: &Footer, buffers: &Buffers<T>, index: u8, number: usize) -> bool {
    u16::from(index) < footer.shards() && target(&buffers.order, index) == Some(number)
}
