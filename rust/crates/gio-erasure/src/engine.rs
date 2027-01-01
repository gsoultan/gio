use std::cell::RefCell;
use std::rc::Rc;

use gio_gf::Coder;
use gio_types::{BlobId, Error};
use kinetio::sync::{Semaphore, SemaphorePermit};

use crate::buffers::{Buffers, Lent, Pool};
use crate::each::each;
use crate::{Cluster, Hasher, Layout, Transport, rank};

/// Buffers a core keeps at least.
const MIN_KEEP: usize = 16;

/// How an engine works.
#[derive(Clone, Copy, Debug)]
pub struct Options {
    /// The length of the blocks that new blobs are cut into.
    pub block: usize,
    /// The longest blob that is mirrored instead of coded. At most `block`.
    pub small: usize,
    /// How many blobs this core stores at a time, if they are not small. More
    /// wait. Each needs memory for a block and its parity.
    pub writes: usize,
    /// How many blobs this core reads at a time, if they do not fit in one
    /// answer of a node. More wait. Each needs memory for a block.
    pub reads: usize,
}

impl Default for Options {
    fn default() -> Self {
        Self { block: 1 << 20, small: 128 << 10, writes: 32, reads: 32 }
    }
}

/// One core's erasure-coding engine. Clones are the same engine.
pub struct Engine<T: Transport>(pub(crate) Rc<Core<T>>);

pub(crate) struct Core<T: Transport> {
    pub(crate) transport: T,
    pub(crate) options: Options,
    cluster: RefCell<Rc<Cluster<T::Node>>>,
    /// A coder for each layout that was needed so far.
    coders: RefCell<Vec<Rc<Coder>>>,
    pub(crate) hasher: Hasher,
    pool: Rc<Pool<T>>,
    writes: Semaphore,
    reads: Semaphore,
}

impl<T: Transport> Clone for Engine<T> {
    fn clone(&self) -> Self {
        Self(self.0.clone())
    }
}

impl<T: Transport> Engine<T> {
    /// An engine for `cluster`.
    #[must_use]
    pub fn new(transport: T, cluster: Cluster<T::Node>, options: Options) -> Self {
        let block = options.block.max(1);
        let options = Options { block, small: options.small.min(block), ..options };
        Self(Rc::new(Core {
            transport,
            options,
            cluster: RefCell::new(Rc::new(cluster)),
            coders: RefCell::default(),
            hasher: Hasher::default(),
            // More than that are in use only while many small blobs are.
            pool: Pool::new(options.writes.saturating_add(options.reads).max(MIN_KEEP)),
            writes: Semaphore::new(options.writes.max(1)),
            reads: Semaphore::new(options.reads.max(1)),
        }))
    }

    /// What moves the shards.
    #[must_use]
    pub fn transport(&self) -> &T {
        &self.0.transport
    }

    /// The nodes that requests are answered with now.
    #[must_use]
    pub fn cluster(&self) -> Rc<Cluster<T::Node>> {
        self.0.cluster.borrow().clone()
    }

    /// Has requests from now on use `cluster`. Those under way go on with the
    /// one they started with.
    pub fn set_cluster(&self, cluster: Cluster<T::Node>) {
        // Dropped only after the borrow has ended.
        let before = self.0.cluster.replace(Rc::new(cluster));
        drop(before);
    }

    /// Frees half of the buffers that no request needed since the last call.
    /// Called now and then, it gives back the memory of a busy hour.
    pub fn trim(&self) {
        self.0.pool.trim();
    }

    /// Deletes a blob. Shards on nodes that do not answer stay behind.
    pub async fn delete(&self, blob: BlobId) {
        let (core, cluster) = (&*self.0, self.cluster());
        each(cluster.members.iter(), |member| async move {
            // Whoever looks for shards without a blob removes what is left.
            let _ = core.transport.delete(&member.node, blob, None).await;
        })
        .await;
    }
}

impl<T: Transport> Core<T> {
    pub(crate) fn buffers(&self) -> Lent<T> {
        Lent::new(&self.pool)
    }

    pub(crate) async fn may_write(&self) -> Result<SemaphorePermit, Error> {
        // Nobody closes it.
        self.writes.acquire().await.map_err(|_| Error::Io(std::io::ErrorKind::Other))
    }

    pub(crate) async fn may_read(&self) -> Result<SemaphorePermit, Error> {
        self.reads.acquire().await.map_err(|_| Error::Io(std::io::ErrorKind::Other))
    }

    /// The coder for `layout`, unless it needs none: one shard is copied, and
    /// without parity there is nothing to compute.
    pub(crate) fn coder(&self, layout: Layout) -> Result<Option<Rc<Coder>>, Error> {
        if layout.data.get() == 1 || layout.parity == 0 {
            return Ok(None);
        }
        let mut coders = self.coders.borrow_mut();
        let known = |coder: &&Rc<Coder>| coder.data() == layout.data && coder.parity() == layout.parity;
        if let Some(coder) = coders.iter().find(known) {
            return Ok(Some(coder.clone()));
        }
        // Only a layout of more than 256 shards has none.
        let coder = Rc::new(Coder::new(layout.data, layout.parity).ok_or(Error::Corrupt)?);
        coders.push(coder.clone());
        Ok(Some(coder))
    }

    /// Finds out which shards of `blob` every node has. A node that does not
    /// answer has none.
    pub(crate) async fn locate(&self, cluster: &Cluster<T::Node>, blob: BlobId, buffers: &mut Buffers<T>) {
        buffers.found.clear();
        buffers.found.resize(cluster.members.len(), None);
        each(cluster.members.iter().zip(&mut buffers.found), |(member, found)| async move {
            *found = self.transport.indexes(&member.node, blob).await.ok();
        })
        .await;
    }
}

/// Orders the nodes that new shards go to; returns how many there are.
pub(crate) fn order<N>(cluster: &Cluster<N>, blob: BlobId, out: &mut Vec<(u64, usize)>) -> usize {
    let active = cluster.members.iter().enumerate().filter(|(_, member)| member.active);
    rank(blob, active.map(|(number, member)| (number, &*member.name)), out);
    out.len()
}
