//! Binary records for gio's logs, pages and messages.
//!
//! [`Writer`] and [`Reader`] put fields one after another into a buffer the
//! caller owns. A record wraps such fields with a version, a length and a
//! CRC-32C, so that a reader can tell a torn write from a damaged one:
//!
//! ```text
//! crc32c (4, big endian) | payload length (4, big endian) | version (1) | payload
//! ```
//!
//! The checksum covers everything after itself. Nothing here allocates or
//! panics, and a length read from the input is never trusted: it is checked
//! against the bytes there are.
//!
//! ```
//! use gio_codec::{Reader, begin_record, read_record};
//!
//! # fn main() -> Result<(), Box<dyn std::error::Error>> {
//! let mut buffer = [0; 64];
//! let mut fields = begin_record(&mut buffer, 1)?;
//! fields.varint(300)?;
//! fields.bytes(b"key")?;
//! let len = fields.finish()?;
//!
//! let (record, rest) = read_record(&buffer[..len], 1024)?;
//! let mut fields = Reader::new(record.payload);
//! assert_eq!(record.version, 1);
//! assert_eq!(fields.varint()?, 300);
//! assert_eq!(fields.bytes(16)?, b"key");
//! fields.finish()?;
//! assert!(rest.is_empty());
//! # Ok(())
//! # }
//! ```

#![forbid(unsafe_code)]

mod fields;
mod record;

pub use fields::{Full, Invalid, MAX_VARINT, Reader, Writer};
pub use record::{HEADER, Record, RecordError, RecordWriter, begin_record, read_record};
