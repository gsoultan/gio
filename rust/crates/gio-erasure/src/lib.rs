//! gio's erasure-coding engine. It spreads every blob over the nodes of a
//! cluster, so that a blob survives the loss of as many nodes as it has parity
//! shards.
//!
//! A blob is cut into blocks of 1 MiB. Each block is split into data shards,
//! parity shards are computed from them, and shard `i` of every block goes to
//! the same node, one after another in that node's file for the blob; see
//! [`gio_format::Footer`]. Small blobs are mirrored instead: one data shard, and
//! every parity shard a copy of it. Which node a shard belongs on follows from
//! the blob's id and the names of the nodes, as in the Go engine, so nodes of
//! both kinds find each other's shards.
//!
//! Each core has an [`Engine`] of its own. It moves shards through a
//! [`Transport`], codes them on the core itself, since coding a block takes tens
//! of microseconds, and keeps its buffers, so that a request allocates nothing.
//! How many requests hold buffers at once is limited; the others wait.

#![forbid(unsafe_code)]

mod buffers;
mod each;
mod engine;
mod get;
mod hasher;
mod layout;
mod put;
mod repair;
mod transport;

pub use each::each;
pub use engine::{Engine, Options};
pub use get::Blob;
pub use hasher::Hasher;
pub use layout::{Layout, rank};
pub use repair::Repair;
pub use transport::{Cluster, Member, Sink, Source, Transport};
