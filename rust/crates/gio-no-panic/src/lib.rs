//! One function for each thing that runs on a request's path. `ci/no-panic.sh`
//! compiles this crate and fails if the machine code of any function here, or
//! of the crates below it, can reach a panic or the allocator.
//!
//! Generic and inlined functions have no machine code until something calls
//! them, so add a call here when a crate gets a new one.

#![forbid(unsafe_code)]

use std::time::Duration;

use gio_codec::{Reader, begin_record, read_record};
use gio_crypto::{HmacKey, Md5, Sha256, equal};
use gio_obs::log::{Level, Logger};
use gio_obs::metrics::{Counter, Gauge, Histogram};
use gio_types::{BlobId, BlobInfo, hex};

/// Parses, prints and makes ids.
pub fn ids(text: &[u8], out: &mut [u8]) -> Option<BlobId> {
    let id = BlobId::parse(text)?;
    hex::encode(id.hex().as_str().as_bytes(), out)?;
    BlobId::random().ok()
}

/// Hashes data in pieces, as an upload does.
pub fn hashes(a: &[u8], b: &[u8]) -> (BlobInfo, [u8; 32]) {
    let (mut md5, mut sha) = (Md5::new(), Sha256::new());
    for piece in [a, b] {
        md5.update(piece);
        sha.update(piece);
    }
    (BlobInfo { size: a.len() as u64, md5: md5.finish() }, sha.finish())
}

/// Checks a request's signature.
pub fn signature(secret: &[u8], message: &[u8], given: &[u8]) -> bool {
    let key = HmacKey::new(secret);
    let mut mac = key.start();
    mac.update(message);
    equal(&mac.finish(), given) || equal(&key.sign(message), given)
}

/// Writes every kind of field.
pub fn write(out: &mut [u8], number: u64, value: &[u8]) -> Option<usize> {
    let mut record = begin_record(out, 1).ok()?;
    record.u8(number as u8).ok()?;
    record.u32(number as u32).ok()?;
    record.u64(number).ok()?;
    record.varint(number).ok()?;
    record.bytes(value).ok()?;
    record.raw(value).ok()?;
    record.finish().ok()
}

/// Reads every kind of field.
pub fn read(bytes: &[u8], max: usize) -> Option<(u64, &[u8])> {
    let (record, _) = read_record(bytes, max).ok()?;
    let mut fields = Reader::new(record.payload);
    let small = u64::from(fields.u8().ok()?) ^ u64::from(fields.u32().ok()?);
    let number = small ^ fields.u64().ok()? ^ fields.varint().ok()?;
    let value = fields.bytes(max).ok()?;
    fields.raw(max).ok()?;
    fields.finish().ok()?;
    Some((number, value))
}

/// Counts and times a request.
pub fn observe(counter: &Counter, gauge: &Gauge, histogram: &Histogram, time: Duration) -> u64 {
    counter.add(1);
    gauge.add(1);
    histogram.observe(time);
    counter.get()
}

/// Logs a request.
pub fn log(path: &str, bytes: u64) {
    let _ = Logger::stderr(Level::Info).info("request").field("path", path).field("bytes", bytes);
}
