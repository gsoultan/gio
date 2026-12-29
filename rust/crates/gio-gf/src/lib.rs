//! Reed-Solomon coding over GF(2^8).
//!
//! A [`Coder`] makes parity shards from data shards, and the [`Decoder`] works
//! out how to make missing data shards from any others. The parity is the same,
//! byte for byte, as that of the Go library `klauspost/reedsolomon`, which wrote
//! the shards of every existing cluster: the tests rebuild its files.
//!
//! The arithmetic runs on the processor's vector instructions where it has
//! them. That is the only unsafe code, all of it in `kernel`, and the tests hold
//! each version against the plain one.

mod coder;
mod decoder;
mod field;
mod kernel;

pub use coder::Coder;
pub use decoder::Decoder;
pub use kernel::path;

/// The shards given do not fit the operation: too few, or of the wrong size.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub struct Mismatch;

impl std::fmt::Display for Mismatch {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.write_str("shards do not fit the code")
    }
}

impl std::error::Error for Mismatch {}
