use std::fmt;
use std::io;

/// Why an engine call failed. Making and returning one does not allocate.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
#[non_exhaustive]
pub enum Error {
    /// The blob does not exist.
    NotFound,
    /// A read starts past the end of the blob.
    OutOfRange,
    /// Too many shards of the blob are lost or unreachable to read it.
    NotEnoughShards,
    /// Too few nodes stored their shard for the write to be safe.
    NoQuorum,
    /// Stored bytes do not match their checksum or format.
    Corrupt,
    /// The caller's data ended early or could not be read.
    Source,
    /// The disk or the network failed.
    Io(io::ErrorKind),
}

impl fmt::Display for Error {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.write_str(match self {
            Self::NotFound => "blob not found",
            Self::OutOfRange => "read past the end of the blob",
            Self::NotEnoughShards => "not enough shards available",
            Self::NoQuorum => "too few nodes stored the blob",
            Self::Corrupt => "stored data is corrupt",
            Self::Source => "the data to store ended early",
            Self::Io(kind) => return write!(f, "I/O error: {kind}"),
        })
    }
}

impl std::error::Error for Error {}

impl From<io::Error> for Error {
    fn from(err: io::Error) -> Self {
        Self::Io(err.kind())
    }
}
