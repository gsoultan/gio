//! What a gio cluster does besides serving requests: it finds the shards that
//! are lost, misplaced or without use, and puts that right.
//!
//! One node does this for all, in a [`Pass`] now and then. It compares what
//! every node has with what the metadata refers to. Both come in the order of
//! the blobs' ids, so they are gone through side by side, and a pass over a
//! hundred million blobs takes no more than a few dozen megabytes. What it finds
//! to do is repaired with the most endangered blobs first, at a [`Pace`] that
//! leaves the disks and the network to clients.

#![forbid(unsafe_code)]

mod heal;
mod ids;
mod lines;
mod pace;
mod references;
mod scan;

pub use heal::{NodeProgress, Pass, Progress};
pub use pace::{Pace, Request};
pub use references::References;
