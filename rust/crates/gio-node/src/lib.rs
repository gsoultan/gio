//! The part of a gio node that is written in Rust. Today that is its shard
//! store: the Go node next to it sends every request for its own shards here,
//! over the same internal API that nodes use among themselves.
//!
//! | Request | Does |
//! |---|---|
//! | `PUT /_gio/v1/shard/<blob>/<index>` | stores a shard file |
//! | `GET /_gio/v1/shard/<blob>/<index>` | reads it, or the part in `Range` |
//! | `DELETE /_gio/v1/shard/<blob>/<index>` | deletes it |
//! | `GET /_gio/v1/shard/<blob>` | the indexes of the blob's shards here, as JSON |
//! | `DELETE /_gio/v1/shard/<blob>` | deletes them all |
//! | `GET /_gio/v1/shards` | every shard, one line each |
//!
//! Every request is signed with the cluster's secret; see
//! [`gio_format::auth`].

#![forbid(unsafe_code)]

mod metrics;
mod secret;
mod server;
mod service;

pub use secret::{from_cluster_file, from_file};
pub use server::{Options, serve};
