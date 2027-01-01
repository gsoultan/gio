//! Nodes that keep their shards in memory, and can fail.
#![allow(dead_code)]

use std::cell::RefCell;
use std::collections::{BTreeMap, BTreeSet};
use std::io::Read;
use std::rc::Rc;

use gio_erasure::{Cluster, Layout, Member, Sink, Source, Transport};
use gio_format::{Entry, Footer, Indexes, ShardName};
use gio_types::{BlobId, Error};

pub const DOWN: Error = Error::Io(std::io::ErrorKind::NotConnected);

#[derive(Default)]
pub struct State {
    pub files: BTreeMap<(BlobId, u8, String), Vec<u8>>,
    pub down: BTreeSet<String>,
    /// Unless zero, reads return pieces of random lengths.
    pub random_reads: u64,
    /// When the shards of a blob were written, if not in 1970.
    pub times: BTreeMap<BlobId, u64>,
}

#[derive(Clone, Default)]
pub struct Memory(pub Rc<RefCell<State>>);

/// Nodes n1, n2 and so on. The first is this one.
pub fn cluster(nodes: usize, layout: Layout) -> Cluster<String> {
    let member = |n| Member { name: format!("n{n}").into(), active: true, node: format!("n{n}") };
    Cluster { members: (1..=nodes).map(member).collect(), local: (nodes > 0).then_some(0), layout }
}

impl Memory {
    pub fn count(&self, blob: BlobId) -> usize {
        self.0.borrow().files.keys().filter(|(id, ..)| *id == blob).count()
    }

    /// Calls `change` with each copy of a shard.
    pub fn change(&self, blob: BlobId, index: u8, mut change: impl FnMut(&mut Vec<u8>)) {
        let mut state = self.0.borrow_mut();
        state
            .files
            .iter_mut()
            .filter(|((id, n, _), _)| (*id, *n) == (blob, index))
            .for_each(|(_, file)| change(file));
    }

    pub fn remove(&self, blob: BlobId, index: u8) {
        self.0.borrow_mut().files.retain(|(id, n, _), _| (*id, *n) != (blob, index));
    }

    pub fn move_to(&self, blob: BlobId, index: u8, node: &str) {
        let mut file = None;
        self.change(blob, index, |found| file = Some(found.clone()));
        self.remove(blob, index);
        if let Some(file) = file {
            self.0.borrow_mut().files.insert((blob, index, node.to_owned()), file);
        }
    }

    fn check(&self, node: &str) -> Result<(), Error> {
        if self.0.borrow().down.contains(node) { Err(DOWN) } else { Ok(()) }
    }
}

pub struct Upload {
    memory: Memory,
    node: String,
    blob: BlobId,
    index: u8,
    length: Option<u64>,
    file: Vec<u8>,
}

impl Sink for Upload {
    async fn write(&mut self, piece: &mut Vec<u8>) -> Result<(), Error> {
        self.memory.check(&self.node)?;
        self.file.extend_from_slice(piece);
        Ok(())
    }

    async fn commit(self) -> Result<(), Error> {
        self.memory.check(&self.node)?;
        let footer = Footer::decode(self.file.last_chunk().unwrap())?;
        assert_eq!(footer.file_size(), Some(self.file.len() as u64));
        assert_eq!(footer.index, self.index);
        assert!(self.length.is_none_or(|length| length == self.file.len() as u64));
        self.memory.0.borrow_mut().files.insert((self.blob, self.index, self.node), self.file);
        Ok(())
    }
}

pub struct Reading {
    bytes: Vec<u8>,
    at: usize,
    random: u64,
}

impl Source for Reading {
    async fn read(&mut self, out: &mut Vec<u8>) -> Result<usize, Error> {
        let mut most = out.capacity() - out.len();
        if self.random != 0 {
            self.random = self.random.wrapping_mul(0x5851_F42D_4C95_7F2D).wrapping_add(1);
            // More than there is room for, too.
            most = (self.random >> 40) as usize % (2 * most + 2);
        }
        let end = self.bytes.len().min(self.at + most.max(1));
        let start = std::mem::replace(&mut self.at, end);
        out.extend_from_slice(&self.bytes[start..end]);
        Ok(end - start)
    }
}

impl Transport for Memory {
    type Node = String;
    type Sink = Upload;
    type Source = Reading;

    async fn put(
        &self,
        node: &String,
        blob: BlobId,
        index: u8,
        length: Option<u64>,
    ) -> Result<Upload, Error> {
        self.check(node)?;
        Ok(Upload { memory: self.clone(), node: node.clone(), blob, index, length, file: Vec::new() })
    }

    async fn get(
        &self,
        node: &String,
        blob: BlobId,
        index: u8,
        at: u64,
        length: u64,
    ) -> Result<Reading, Error> {
        self.check(node)?;
        let state = self.0.borrow();
        let file = state.files.get(&(blob, index, node.clone())).ok_or(Error::NotFound)?;
        let end = at + length;
        assert!(length > 0 && end <= file.len() as u64, "{at} {length} of {}", file.len());
        Ok(Reading { bytes: file[at as usize..end as usize].to_vec(), at: 0, random: state.random_reads })
    }

    async fn tail(
        &self,
        node: &String,
        blob: BlobId,
        index: u8,
        length: u64,
        out: &mut Vec<u8>,
    ) -> Result<u64, Error> {
        self.check(node)?;
        let state = self.0.borrow();
        let file = state.files.get(&(blob, index, node.clone())).ok_or(Error::NotFound)?;
        out.clear();
        out.extend_from_slice(&file[file.len().saturating_sub(length as usize)..]);
        Ok(file.len() as u64)
    }

    async fn indexes(&self, node: &String, blob: BlobId) -> Result<Indexes, Error> {
        self.check(node)?;
        let mut found = Indexes::default();
        for (id, index, holder) in self.0.borrow().files.keys() {
            if *id == blob && holder == node {
                found.insert(*index);
            }
        }
        Ok(found)
    }

    async fn delete(&self, node: &String, blob: BlobId, index: Option<u8>) -> Result<(), Error> {
        self.check(node)?;
        let gone =
            |id, n, holder: &String| id == blob && holder == node && index.is_none_or(|index| index == n);
        self.0.borrow_mut().files.retain(|(id, n, holder), _| !gone(*id, *n, holder));
        Ok(())
    }

    async fn list(&self, node: &String) -> Result<Reading, Error> {
        self.check(node)?;
        let state = self.0.borrow();
        let mut bytes = Vec::new();
        for ((blob, index, holder), file) in &state.files {
            if holder == node {
                let total = Footer::decode(file.last_chunk().unwrap())?.shards();
                let name = ShardName { blob: *blob, index: *index, total };
                let entry = Entry {
                    name,
                    size: file.len() as u64,
                    modified: state.times.get(blob).copied().unwrap_or(0),
                };
                bytes.extend_from_slice(entry.line().as_bytes());
            }
        }
        Ok(Reading { bytes, at: 0, random: state.random_reads })
    }
}

/// A blob on its way in.
pub struct Body<'a> {
    pub source: &'a mut dyn Read,
    pub piece: usize,
}

impl Source for Body<'_> {
    async fn read(&mut self, out: &mut Vec<u8>) -> Result<usize, Error> {
        let start = out.len();
        out.resize(start + self.piece, 0);
        let n = self.source.read(&mut out[start..]).map_err(|_| Error::Source)?;
        out.truncate(start + n);
        Ok(n)
    }
}
