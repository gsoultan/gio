//! The part of a gio node that is written in Rust: its storage engine. The Go
//! node next to it, which speaks S3, sends it the blobs. In a cluster the engine
//! spreads each over the nodes, whose engines keep its shards; see
//! [`gio_erasure`]. A single node keeps blobs whole.
//!
//! | Request | Does |
//! |---|---|
//! | `PUT /_gio/v1/shard/<blob>/<index>` | stores a shard file |
//! | `GET /_gio/v1/shard/<blob>/<index>` | reads it, or the part in `Range` |
//! | `DELETE /_gio/v1/shard/<blob>/<index>` | deletes it |
//! | `GET /_gio/v1/shard/<blob>` | the indexes of the blob's shards here, as JSON |
//! | `DELETE /_gio/v1/shard/<blob>` | deletes them all |
//! | `GET /_gio/v1/shards` | every shard, one line each |
//! | `PUT /_gio/v1/cluster/<SHA-256>` | takes the list of the cluster's nodes |
//! | `PUT`, `GET`, `HEAD`, `DELETE /_gio/v1/blob/<blob>` | the blob API of docs/blob-api.md |
//! | `POST /_gio/v1/heal/<time>` | finds and repairs what is lost or misplaced, and deletes what is not in use |
//! | `POST /_gio/v1/relayout/<blob>` | gives a blob the layout of new ones |
//!
//! A single node only has the blob API.
//!
//! Every request is signed with the cluster's secret; see
//! [`gio_format::auth`].

#![forbid(unsafe_code)]

mod blobs;
mod heal;
mod members;
mod metrics;
mod nodes;
mod secret;
mod server;
mod service;
mod shards;

pub use secret::{from_cluster_file, from_file};
pub use server::{Addr, Data, Options, serve};
