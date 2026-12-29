use std::cell::{Cell, RefCell};
use std::ops::{Deref, DerefMut};
use std::rc::Rc;

use gio_format::Indexes;
use gio_gf::Decoder;

use crate::Transport;
use crate::get::{Memory, Place};
use crate::put::Slot;

/// What a request works with. Empty, it owns no memory; what it once needed, it
/// keeps for the next request.
pub(crate) struct Buffers<T: Transport> {
    /// The nodes in the order of the blob's shards; see [`crate::rank`].
    pub(crate) order: Vec<(u64, usize)>,
    /// Chunks on their way out, or shards that were computed. Places take the
    /// memory for theirs from the end of this, so that writes and reads do not
    /// each keep their own.
    pub(crate) shards: Vec<Vec<u8>>,
    pub(crate) sinks: Vec<Slot<T::Sink>>,
    /// Where a blob's shards are read.
    pub(crate) places: Vec<Place<T::Source>>,
    /// The rest of the memory of places that are gone.
    pub(crate) spare: Vec<Vec<u8>>,
    /// What each node says it has.
    pub(crate) found: Vec<Option<Indexes>>,
    /// The end of a shard file, or a piece of a blob that is being stored.
    pub(crate) piece: Vec<u8>,
    pub(crate) decoder: Decoder,
}

// Not derived: that would ask it of the transport too.
impl<T: Transport> Default for Buffers<T> {
    fn default() -> Self {
        Self {
            order: Vec::new(),
            shards: Vec::new(),
            sinks: Vec::new(),
            places: Vec::new(),
            spare: Vec::new(),
            found: Vec::new(),
            piece: Vec::new(),
            decoder: Decoder::new(),
        }
    }
}

impl<T: Transport> Buffers<T> {
    /// Lets go of every shard being written or read, but not of the memory.
    pub(crate) fn release(&mut self) {
        self.sinks.clear();
        // The first place comes last, and so gets the same memory again.
        for place in self.places.drain(..).rev() {
            self.shards.push(place.memory.shard);
            self.spare.push(place.memory.early);
        }
    }

    /// Memory for a place.
    pub(crate) fn memory(shards: &mut Vec<Vec<u8>>, spare: &mut Vec<Vec<u8>>) -> Memory {
        Memory { shard: shards.pop().unwrap_or_default(), early: spare.pop().unwrap_or_default() }
    }
}

/// The buffers that no request is using.
pub(crate) struct Pool<T: Transport> {
    unused: RefCell<Vec<Buffers<T>>>,
    /// The fewest there were since the pool was trimmed.
    fewest: Cell<usize>,
    /// How many it may hold.
    keep: usize,
}

impl<T: Transport> Pool<T> {
    pub(crate) fn new(keep: usize) -> Rc<Self> {
        Rc::new(Self { unused: RefCell::default(), fewest: Cell::new(0), keep })
    }

    /// Frees half of the buffers that were not needed since the last call, so
    /// that a steady load never has to allocate them again.
    pub(crate) fn trim(&self) {
        if let Ok(mut unused) = self.unused.try_borrow_mut() {
            // The last ones are used first, so the first were not used.
            let count = self.fewest.get().div_ceil(2).min(unused.len());
            unused.drain(..count);
            self.fewest.set(unused.len());
        }
    }
}

/// Buffers that go back to their pool, also if the request is dropped.
pub(crate) struct Lent<T: Transport> {
    pool: Rc<Pool<T>>,
    buffers: Buffers<T>,
}

impl<T: Transport> Lent<T> {
    pub(crate) fn new(pool: &Rc<Pool<T>>) -> Self {
        let kept = pool.unused.try_borrow_mut().ok().and_then(|mut unused| {
            let kept = unused.pop();
            pool.fewest.set(pool.fewest.get().min(unused.len()));
            kept
        });
        Self { pool: pool.clone(), buffers: kept.unwrap_or_default() }
    }
}

impl<T: Transport> Deref for Lent<T> {
    type Target = Buffers<T>;

    fn deref(&self) -> &Buffers<T> {
        &self.buffers
    }
}

impl<T: Transport> DerefMut for Lent<T> {
    fn deref_mut(&mut self) -> &mut Buffers<T> {
        &mut self.buffers
    }
}

impl<T: Transport> Drop for Lent<T> {
    fn drop(&mut self) {
        // First, since dropping a shard may take a while.
        self.buffers.release();
        if let Ok(mut unused) = self.pool.unused.try_borrow_mut()
            && unused.len() < self.pool.keep
        {
            unused.push(std::mem::take(&mut self.buffers));
        }
    }
}
