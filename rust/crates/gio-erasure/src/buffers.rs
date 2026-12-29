use std::cell::RefCell;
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
    /// Chunks on their way out, or shards that were computed.
    pub(crate) shards: Vec<Vec<u8>>,
    pub(crate) sinks: Vec<Slot<T::Sink>>,
    /// Where a blob's shards are read.
    pub(crate) places: Vec<Place<T::Source>>,
    /// The memory of places that are gone.
    pub(crate) spare: Vec<Memory>,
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
        self.spare.extend(self.places.drain(..).map(|place| place.memory));
    }
}

/// The buffers that no request is using.
pub(crate) type Pool<T> = Rc<RefCell<Vec<Buffers<T>>>>;

/// Buffers that go back to their pool, also if the request is dropped.
pub(crate) struct Lent<T: Transport> {
    pool: Pool<T>,
    buffers: Buffers<T>,
}

impl<T: Transport> Lent<T> {
    pub(crate) fn new(pool: &Pool<T>) -> Self {
        let kept = pool.try_borrow_mut().ok().and_then(|mut pool| pool.pop());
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
        if let Ok(mut pool) = self.pool.try_borrow_mut() {
            pool.push(std::mem::take(&mut self.buffers));
        }
    }
}
