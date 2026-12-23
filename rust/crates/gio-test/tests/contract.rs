//! The contract runner itself: it accepts a right engine and catches wrong
//! ones.

use std::collections::HashMap;
use std::io::Read;
use std::panic::catch_unwind;

use gio_crypto::Md5;
use gio_test::contract::{self, Engine};
use gio_types::{BlobId, BlobInfo, Error};

/// What the engine gets wrong.
#[derive(Clone, Copy, PartialEq)]
enum Flaw {
    None,
    KeepsPartialBlobs,
    IgnoresRanges,
    KeepsDeleted,
    ForgetsMd5,
}

struct Memory {
    blobs: HashMap<BlobId, Vec<u8>>,
    flaw: Flaw,
}

impl Memory {
    fn blob(&self, id: BlobId) -> Result<&[u8], Error> {
        self.blobs.get(&id).map(Vec::as_slice).ok_or(Error::NotFound)
    }
}

impl Engine for Memory {
    fn put(&mut self, id: BlobId, source: &mut dyn Read) -> Result<BlobInfo, Error> {
        let mut bytes = Vec::new();
        let read = source.read_to_end(&mut bytes);
        if self.flaw != Flaw::KeepsPartialBlobs {
            read?;
        }
        self.blobs.insert(id, bytes);
        self.stat(id)
    }

    fn get(&mut self, id: BlobId, offset: u64, len: Option<u64>) -> Result<Vec<u8>, Error> {
        let blob = self.blob(id)?;
        if self.flaw == Flaw::IgnoresRanges {
            return Ok(blob.to_vec());
        }
        let rest = blob.get(offset as usize..).ok_or(Error::OutOfRange)?;
        Ok(rest[..rest.len().min(len.unwrap_or(u64::MAX) as usize)].to_vec())
    }

    fn delete(&mut self, id: BlobId) -> Result<(), Error> {
        if self.flaw != Flaw::KeepsDeleted {
            self.blobs.remove(&id);
        }
        Ok(())
    }

    fn stat(&mut self, id: BlobId) -> Result<BlobInfo, Error> {
        let blob = self.blob(id)?;
        let md5 = if self.flaw == Flaw::ForgetsMd5 { [0; 16] } else { Md5::digest(blob) };
        Ok(BlobInfo { size: blob.len() as u64, md5 })
    }
}

fn open(flaw: Flaw) -> Memory {
    Memory { blobs: HashMap::new(), flaw }
}

#[test]
#[cfg_attr(miri, ignore = "hashes megabytes")]
fn a_right_engine_passes() {
    contract::run(|| open(Flaw::None));
}

#[test]
#[cfg_attr(miri, ignore = "hashes megabytes")]
fn wrong_engines_fail() {
    for flaw in [Flaw::KeepsPartialBlobs, Flaw::IgnoresRanges, Flaw::KeepsDeleted, Flaw::ForgetsMd5] {
        assert!(catch_unwind(|| contract::run(|| open(flaw))).is_err(), "flaw {} passed", flaw as u8);
    }
}

#[test]
#[cfg_attr(miri, ignore = "reads a file")]
fn the_erasure_contract_parses() {
    let cases = contract::parse(&gio_test::data::text("erasure.contract"));
    assert!(cases.len() >= 10);
    for case in cases {
        assert_eq!(case.steps[0].op, "cluster", "{}", case.name);
        assert!(case.steps[0].number("nodes").is_some());
    }
}
