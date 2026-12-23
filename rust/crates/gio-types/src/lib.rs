//! Types every gio crate shares: blob ids, blob information and errors.

#![forbid(unsafe_code)]

mod error;
pub mod hex;
mod id;

pub use error::Error;
pub use id::{BlobId, HexId, InvalidId};

/// What the engine knows about a stored blob.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub struct BlobInfo {
    /// The blob's length in bytes.
    pub size: u64,
    /// The MD5 of its bytes, which S3 uses as the ETag.
    pub md5: [u8; 16],
}
