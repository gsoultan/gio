//! What gio's nodes keep on disk and say to each other: the shard file, the
//! names of shard files, and the paths, listings, ranges and signatures of the
//! internal API. The Go engine reads and writes the same bytes.
//!
//! Everything here is a pure function of its input. Nothing allocates, and
//! nothing panics, whatever the bytes are.

#![forbid(unsafe_code)]

pub mod auth;
mod footer;
mod indexes;
mod name;
pub mod range;
pub mod route;
mod text;
mod verify;

pub use footer::{CRC, FOOTER, Footer, Tail};
pub use indexes::Indexes;
pub use name::{Entry, MAX_LINE, MAX_TOTAL, ShardName, temporary_name};
pub use text::Text;
pub use verify::Verifier;

/// The bytes are not a shard, or not the one they should be.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub struct Corrupt;

impl core::fmt::Display for Corrupt {
    fn fmt(&self, f: &mut core::fmt::Formatter<'_>) -> core::fmt::Result {
        f.write_str("the shard is corrupt")
    }
}

impl core::error::Error for Corrupt {}

impl From<Corrupt> for gio_types::Error {
    fn from(_: Corrupt) -> Self {
        Self::Corrupt
    }
}
