#![allow(async_fn_in_trait, reason = "every future stays on the core that made it")]

use gio_format::Indexes;
use gio_types::{BlobId, Error};

use crate::Layout;

/// Bytes that arrive in pieces.
pub trait Source {
    /// Appends some bytes to `out`, as many as are there and not many more than
    /// it has room for. Zero is the end, and only the proper end: bytes that are
    /// cut off are an error.
    ///
    /// # Errors
    ///
    /// Fails if the bytes cannot be read. The source is of no use after that.
    async fn read(&mut self, out: &mut Vec<u8>) -> Result<usize, Error>;
}

/// A shard file on its way to a node. Dropped before [`Sink::commit`], it leaves
/// nothing behind.
pub trait Sink {
    /// Writes the next piece. The buffer comes back as it was.
    ///
    /// # Errors
    ///
    /// Fails if the node does. The sink is of no use after that.
    async fn write(&mut self, piece: &mut Vec<u8>) -> Result<(), Error>;

    /// The file is complete. Returns when the node has it for good.
    ///
    /// # Errors
    ///
    /// Fails if the node does, or finds the file damaged.
    async fn commit(self) -> Result<(), Error>;
}

/// Moves shards to and from nodes. A call that a node does not answer must fail
/// in the end; the engine sets no time limits.
///
/// A connection to a node that was kept from an earlier call may turn out to be
/// closed. The transport tries another one itself where it can. While a shard is
/// written it cannot, and then the calls of [`Sink`] fail with
/// [`ErrorKind::ConnectionAborted`](std::io::ErrorKind::ConnectionAborted): the
/// engine starts once more if it still has all of the shard.
pub trait Transport {
    /// How a node is reached.
    type Node;
    /// A shard being written.
    type Sink: Sink;
    /// A shard being read.
    type Source: Source;

    /// Starts to store shard `index` of `blob`. `length` is how long its file
    /// will be, if that is known.
    ///
    /// # Errors
    ///
    /// Fails if the node does.
    async fn put(
        &self,
        node: &Self::Node,
        blob: BlobId,
        index: u8,
        length: Option<u64>,
    ) -> Result<Self::Sink, Error>;

    /// Starts to read `length` bytes of a shard file, which has that many, from
    /// offset `at`.
    ///
    /// # Errors
    ///
    /// Fails with [`Error::NotFound`] if the node does not have the shard, and
    /// otherwise if the node does.
    async fn get(
        &self,
        node: &Self::Node,
        blob: BlobId,
        index: u8,
        at: u64,
        length: u64,
    ) -> Result<Self::Source, Error>;

    /// Reads the last `length` bytes of a shard file into `out`, or all of it if
    /// it is shorter, in place of what `out` held. Returns how long the file is.
    ///
    /// # Errors
    ///
    /// As [`Transport::get`].
    async fn tail(
        &self,
        node: &Self::Node,
        blob: BlobId,
        index: u8,
        length: u64,
        out: &mut Vec<u8>,
    ) -> Result<u64, Error>;

    /// Which shards of `blob` the node has.
    ///
    /// # Errors
    ///
    /// Fails if the node does.
    async fn indexes(&self, node: &Self::Node, blob: BlobId) -> Result<Indexes, Error>;

    /// Deletes shard `index` of `blob` on the node, or every shard of it there
    /// without one. That there is none is not an error.
    ///
    /// # Errors
    ///
    /// Fails if the node does.
    async fn delete(&self, node: &Self::Node, blob: BlobId, index: Option<u8>) -> Result<(), Error>;

    /// Starts to list every shard on the node: a line for each, as
    /// [`Entry::line`](gio_format::Entry::line) writes them, in the order of
    /// their blobs.
    ///
    /// # Errors
    ///
    /// Fails if the node does.
    async fn list(&self, node: &Self::Node) -> Result<Self::Source, Error>;
}

/// A node of the cluster.
#[derive(Clone, Debug)]
pub struct Member<N> {
    /// Its name, which decides what is placed on it.
    pub name: Box<str>,
    /// Whether new shards go there. One that is being emptied may still hold
    /// old ones.
    pub active: bool,
    /// How to reach it.
    pub node: N,
}

/// The nodes, and how blobs are laid out on them.
#[derive(Clone, Debug)]
pub struct Cluster<N> {
    /// Every node that may hold shards.
    pub members: Vec<Member<N>>,
    /// Which of them is this one, if it is among them. Its shards are preferred.
    pub local: Option<usize>,
    /// The layout of large blobs, if there are enough nodes.
    pub layout: Layout,
}
