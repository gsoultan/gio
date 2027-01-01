use std::cell::Cell;
use std::rc::Rc;

use gio_erasure::{Cluster, Engine, Transport, each};
use gio_store::Store;
use gio_types::{BlobId, Error};

use crate::ids::blobs;
use crate::references::References;
use crate::scan::{Found, scan};

/// What a pass has found and done so far.
#[derive(Debug, Default)]
pub struct Progress {
    /// Blobs that the metadata refers to.
    pub blobs: Cell<u64>,
    /// Blobs that wait to be repaired.
    pub waiting: Cell<u64>,
    /// Shards copied from another node to the one they belong on.
    pub copied: Cell<u64>,
    /// Shards computed from others.
    pub rebuilt: Cell<u64>,
    /// Shards removed from nodes they do not belong on.
    pub removed: Cell<u64>,
    /// Blobs that could not be repaired.
    pub failed: Cell<u64>,
    /// Blobs of which no node has anything.
    pub missing: Cell<u64>,
    /// Blobs deleted because nothing refers to them.
    pub collected: Cell<u64>,
    /// Every node of the cluster.
    pub nodes: Vec<NodeProgress>,
}

/// A node, as a pass has found it.
#[derive(Debug)]
pub struct NodeProgress {
    /// Its name.
    pub name: Box<str>,
    /// Whether it did not list its shards.
    pub down: Cell<bool>,
    /// Blobs of which it had a shard when the pass began, without those that
    /// nothing refers to.
    pub blobs: Cell<u64>,
}

pub(crate) fn add(number: &Cell<u64>, more: u64) {
    number.set(number.get().saturating_add(more));
}

/// One pass over all blobs of the cluster.
pub struct Pass<T: Transport> {
    engine: Engine<T>,
    cluster: Rc<Cluster<T::Node>>,
    store: Store,
    cutoff: u64,
    progress: Progress,
}

impl<T: Transport> Pass<T> {
    /// A pass over the nodes that `engine` has now. It may delete blobs without a
    /// reference if they were written before `cutoff`, in seconds since 1970.
    /// What is too much for the memory goes to the disk of `store`.
    #[must_use]
    pub fn new(engine: &Engine<T>, store: &Store, cutoff: u64) -> Self {
        let cluster = engine.cluster();
        let node =
            |name: &str| NodeProgress { name: name.into(), down: Cell::default(), blobs: Cell::default() };
        let nodes = cluster.members.iter().map(|member| node(&member.name)).collect();
        let progress = Progress { nodes, ..Progress::default() };
        Self { engine: engine.clone(), cluster, store: store.clone(), cutoff, progress }
    }

    /// How far it is.
    #[must_use]
    pub fn progress(&self) -> &Progress {
        &self.progress
    }

    /// Compares what the nodes have with `references`, which must be all there
    /// are, deletes what nothing refers to, and repairs the rest. `pace` is called
    /// with the number of bytes that are about to be moved. `failed` gets every
    /// blob that cannot be repaired, and [`Error::NotFound`] for those of which
    /// nothing is left. A blob that was deleted after `references` were read is
    /// among them too.
    ///
    /// # Errors
    ///
    /// Fails if the disk does that holds what is too much for the memory.
    /// Dropping this stops the pass, which does no harm.
    pub async fn run(
        &self,
        mut references: References,
        pace: &impl AsyncFn(u64),
        failed: &impl Fn(BlobId, Error),
    ) -> Result<(), Error> {
        let (engine, progress) = (&self.engine, &self.progress);
        let found = Found::new(self.store.scratch());
        let found = scan(engine, &self.cluster, &mut references, self.cutoff, found, progress).await?;
        drop(references);
        let Found { mut damaged, mut garbage, scratch } = found;
        let mut some = Vec::new();
        // First, because it makes room.
        while garbage.take(&scratch, &mut some).await? {
            each(blobs(&some), |blob| async move {
                pace(0).await;
                engine.delete(blob).await;
                add(&progress.collected, 1);
            })
            .await;
        }
        for ids in &mut damaged {
            while ids.take(&scratch, &mut some).await? {
                each(blobs(&some), |blob| async move {
                    let (done, result) = engine.repair(blob, pace).await;
                    add(&progress.copied, done.copied);
                    add(&progress.rebuilt, done.rebuilt);
                    add(&progress.removed, done.removed);
                    progress.waiting.set(progress.waiting.get().saturating_sub(1));
                    if let Err(err) = result {
                        let lost = err == Error::NotFound;
                        add(if lost { &progress.missing } else { &progress.failed }, 1);
                        failed(blob, err);
                    }
                })
                .await;
            }
        }
        Ok(())
    }
}
