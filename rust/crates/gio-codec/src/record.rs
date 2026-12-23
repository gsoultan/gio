use core::fmt;
use core::ops::{Deref, DerefMut};

use gio_crypto::{crc32c, crc32c_append};

use crate::{Full, Writer};

/// Bytes in front of a record's payload.
pub const HEADER: usize = 9;

/// A record that was read and checked.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub struct Record<'a> {
    /// The version of the payload's format.
    pub version: u8,
    /// The fields.
    pub payload: &'a [u8],
}

/// Why no record could be read.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum RecordError {
    /// The bytes end before the record does. At the end of a log this is a
    /// write that a crash cut short; from a stream, more bytes are needed.
    Incomplete,
    /// The bytes are not a record, or were changed.
    Corrupt,
}

impl fmt::Display for RecordError {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.write_str(match self {
            Self::Incomplete => "incomplete record",
            Self::Corrupt => "corrupt record",
        })
    }
}

impl core::error::Error for RecordError {}

/// Writes the payload of a record. Made by [`begin_record`]; the record is
/// valid only after [`RecordWriter::finish`].
#[derive(Debug)]
pub struct RecordWriter<'a> {
    header: &'a mut [u8; HEADER],
    fields: Writer<'a>,
    version: u8,
}

/// Starts a record at the front of `out`.
///
/// # Errors
///
/// Fails if not even the header fits.
pub fn begin_record(out: &mut [u8], version: u8) -> Result<RecordWriter<'_>, Full> {
    let (header, payload) = out.split_first_chunk_mut().ok_or(Full)?;
    Ok(RecordWriter { header, fields: Writer::new(payload), version })
}

impl<'a> Deref for RecordWriter<'a> {
    type Target = Writer<'a>;

    fn deref(&self) -> &Writer<'a> {
        &self.fields
    }
}

impl<'a> DerefMut for RecordWriter<'a> {
    fn deref_mut(&mut self) -> &mut Writer<'a> {
        &mut self.fields
    }
}

impl RecordWriter<'_> {
    /// Writes the header. Returns the length of the whole record.
    ///
    /// # Errors
    ///
    /// Fails if the payload is 4 GiB or more.
    pub fn finish(self) -> Result<usize, Full> {
        let payload = self.fields.written();
        let len = u32::try_from(payload.len()).map_err(|_| Full)?;
        let [l0, l1, l2, l3] = len.to_be_bytes();
        let covered = [l0, l1, l2, l3, self.version];
        let [c0, c1, c2, c3] = crc32c_append(crc32c(&covered), payload).to_be_bytes();
        *self.header = [c0, c1, c2, c3, l0, l1, l2, l3, self.version];
        payload.len().checked_add(HEADER).ok_or(Full)
    }
}

/// Reads the record at the front of `bytes`, and returns it with what follows.
///
/// `max` is the largest payload the caller expects. It keeps a damaged length
/// from passing for a record that has not arrived yet.
///
/// # Errors
///
/// Fails if the record is cut short or damaged.
pub fn read_record(bytes: &[u8], max: usize) -> Result<(Record<'_>, &[u8]), RecordError> {
    let (header, rest) = bytes.split_first_chunk::<HEADER>().ok_or(RecordError::Incomplete)?;
    let [c0, c1, c2, c3, l0, l1, l2, l3, version] = *header;
    let len = u32::from_be_bytes([l0, l1, l2, l3]) as usize;
    if len > max {
        return Err(RecordError::Corrupt);
    }
    let (payload, rest) = rest.split_at_checked(len).ok_or(RecordError::Incomplete)?;
    let crc = crc32c_append(crc32c(&[l0, l1, l2, l3, version]), payload);
    if crc != u32::from_be_bytes([c0, c1, c2, c3]) {
        return Err(RecordError::Corrupt);
    }
    Ok((Record { version, payload }, rest))
}
