//! The engine on nodes in memory, against what the Go engine does too, and
//! against random blobs, layouts and failures.
#![allow(clippy::unwrap_used, clippy::indexing_slicing, clippy::arithmetic_side_effects, clippy::panic)]

mod common;

use std::collections::HashMap;
use std::io::Read;
use std::num::NonZeroU8;

use common::{Body, Memory, cluster};
use gio_crypto::Md5;
use gio_erasure::{Engine, Layout, Options, rank};
use gio_format::{Footer, Verifier};
use gio_test::contract::{self, run_step};
use gio_test::data::{bytes, golden, hex, text};
use gio_test::prop::check;
use gio_types::{BlobId, BlobInfo, Error};

fn layout(data: u64, parity: u64) -> Layout {
    Layout { data: NonZeroU8::new(data as u8).unwrap(), parity: parity as u8 }
}

/// The engine as the contract runner calls it.
struct Blocking {
    runtime: kinetio::Runtime,
    engine: Engine<Memory>,
}

impl Blocking {
    fn new(nodes: usize, layout: Layout, options: Options) -> Self {
        let engine = Engine::new(Memory::default(), cluster(nodes, layout), options);
        Self { runtime: kinetio::Runtime::new().unwrap(), engine }
    }

    fn read(&self, id: BlobId, start: u64, end: u64) -> Result<Vec<u8>, Error> {
        self.runtime.block_on(async {
            let mut blob = self.engine.open(id).await?;
            if start > blob.info().size {
                return Err(Error::OutOfRange);
            }
            blob.select(start, end);
            let mut out = Vec::new();
            while let Some(piece) = blob.next().await? {
                assert!(!piece.is_empty());
                out.extend_from_slice(piece);
            }
            Ok(out)
        })
    }
}

impl contract::Engine for Blocking {
    fn put(&mut self, id: BlobId, source: &mut dyn Read) -> Result<BlobInfo, Error> {
        let mut body = Body { source, piece: 10_000 };
        self.runtime.block_on(self.engine.put(id, &mut body))
    }

    fn get(&mut self, id: BlobId, offset: u64, len: Option<u64>) -> Result<Vec<u8>, Error> {
        self.read(id, offset, len.map_or(u64::MAX, |len| offset + len))
    }

    fn delete(&mut self, id: BlobId) -> Result<(), Error> {
        self.runtime.block_on(self.engine.delete(id));
        Ok(())
    }

    fn stat(&mut self, id: BlobId) -> Result<BlobInfo, Error> {
        self.runtime.block_on(self.engine.stat(id))
    }
}

#[test]
fn meets_the_engine_contract() {
    for (nodes, data, parity) in [(1, 1, 0), (3, 2, 1), (6, 4, 2)] {
        contract::run(|| Blocking::new(nodes, layout(data, parity), Options::default()));
    }
}

/// The name of the node that a shard of a blob belongs on.
fn holder(engine: &Engine<Memory>, id: BlobId, index: usize) -> String {
    let cluster = engine.cluster();
    let mut order = Vec::new();
    rank(id, cluster.members.iter().enumerate().map(|(n, m)| (n, &*m.name)), &mut order);
    cluster.members[order[index].1].name.to_string()
}

#[test]
fn meets_the_erasure_contract() {
    let mut run = 0;
    for case in contract::parse(&text("erasure.contract")) {
        run += 1;
        let mut engine = Blocking::new(1, Layout::SINGLE, Options::default());
        let mut blobs = HashMap::new();
        for step in &case.steps {
            let at = format!("erasure.contract:{} ({})", step.line, case.name);
            let number = |name: &str| step.number(name);
            if step.op == "cluster" {
                let options = Options {
                    block: number("block").unwrap_or(1 << 20) as usize,
                    small: number("small").unwrap_or(128 << 10) as usize,
                    ..Options::default()
                };
                let layout = layout(number("data").unwrap(), number("parity").unwrap());
                engine = Blocking::new(number("nodes").unwrap() as usize, layout, options);
                continue;
            }
            let next = BlobId(bytes(blobs.len() as u64, 16).try_into().unwrap());
            let known = step.blob.clone().map(|name| blobs.entry(name).or_insert_with(|| (next, Vec::new())));
            let memory = engine.engine.transport().clone();
            let result = match (step.op.as_str(), known) {
                ("up", _) => {
                    memory.0.borrow_mut().down.clear();
                    Ok(())
                }
                ("down", None) => {
                    let node = step.text("node").unwrap().to_owned();
                    memory.0.borrow_mut().down.insert(node);
                    Ok(())
                }
                ("down", Some((id, _))) => {
                    let node = holder(&engine.engine, *id, number("rank").unwrap() as usize);
                    memory.0.borrow_mut().down.insert(node);
                    Ok(())
                }
                ("wipe", Some((id, _))) => {
                    let node = holder(&engine.engine, *id, number("rank").unwrap() as usize);
                    memory.0.borrow_mut().files.retain(|(_, _, holder), _| *holder != node);
                    Ok(())
                }
                ("add-nodes", _) => {
                    let before = engine.engine.cluster();
                    let count = before.members.len() + number("count").unwrap() as usize;
                    engine.engine.set_cluster(cluster(count, before.layout));
                    Ok(())
                }
                ("heal", Some((id, _))) => {
                    let (done, result) = engine.runtime.block_on(engine.engine.repair(*id, &async |_| {}));
                    if let Some(rebuilt) = number("rebuilt") {
                        assert_eq!(done.rebuilt, rebuilt, "{at}");
                    }
                    result
                }
                ("placed", Some((id, _))) => {
                    let count = number("count").unwrap() as usize;
                    assert_eq!(memory.count(*id), count, "{at}");
                    for index in 0..count {
                        let node = holder(&engine.engine, *id, index);
                        assert!(memory.0.borrow().files.contains_key(&(*id, index as u8, node)), "{at}");
                    }
                    Ok(())
                }
                ("shards", Some((id, _))) => {
                    assert_eq!(memory.count(*id), number("count").unwrap() as usize, "{at}");
                    Ok(())
                }
                ("corrupt", Some((id, _))) => {
                    memory.change(*id, number("shard").unwrap() as u8, |file| {
                        file[number("at").unwrap() as usize] ^= 0xff;
                    });
                    Ok(())
                }
                ("scrub", Some((id, _))) => {
                    let mut result = Ok(());
                    memory.change(*id, number("shard").unwrap() as u8, |file| result = verify(file));
                    result
                }
                (_, Some((id, content))) => run_step(&mut engine, step, *id, content, &at),
                (op, None) => panic!("{at}: {op} of no blob"),
            };
            assert_eq!(result.is_err(), step.fails, "{at}: {} returned {result:?}", step.op);
        }
    }
    assert!(run > 8, "{run} cases");
}

fn verify(file: &[u8]) -> Result<(), Error> {
    let mut verifier = Verifier::new(Footer::decode(file.last_chunk().unwrap())?);
    verifier.push(file)?;
    Ok(verifier.finish()?)
}

/// The same blobs become the same files as in Go, and Go's files are read back
/// with any one of them, or any that may be lost, gone.
#[test]
fn golden_blobs() {
    for (n, blob) in golden().iter().enumerate() {
        let shards = usize::from(blob.data + blob.parity);
        let id = BlobId(bytes(n as u64, 16).try_into().unwrap());
        let small = if blob.data == 1 { blob.block } else { 1 };
        let options = Options { block: blob.block, small, ..Options::default() };
        let mut engine = Blocking::new(shards, layout(blob.data.into(), blob.parity.into()), options);
        contract::Engine::put(&mut engine, id, &mut &blob.content[..]).unwrap();
        let memory = engine.engine.transport().clone();
        assert_eq!(memory.count(id), shards, "{}", blob.name);
        for (index, want) in blob.shards.iter().enumerate() {
            memory.change(id, index as u8, |file| assert!(file == want, "{}: shard {index}", blob.name));
        }
        let info = contract::Engine::stat(&mut engine, id).unwrap();
        assert_eq!((info.size, hex(&info.md5)), (blob.content.len() as u64, blob.md5.clone()));
        for lost in (0u32..1 << shards).filter(|lost| lost.count_ones() == blob.parity.into()) {
            let down = (0..shards).filter(|n| lost >> n & 1 == 1).map(|n| holder(&engine.engine, id, n));
            memory.0.borrow_mut().down = down.collect();
            assert!(engine.read(id, 0, u64::MAX).unwrap() == blob.content, "{} without {lost:b}", blob.name);
        }
    }
}

#[test]
fn any_blob_comes_back_whatever_fails() {
    check("blobs", if cfg!(miri) { 100 } else { 1500 }, |g| {
        let nodes = 1 + g.below(9);
        let wanted = layout(1 + g.below(6) as u64, g.below(4) as u64);
        let block = 1 + g.size(3000);
        let options = Options { block, small: g.size(block), ..Options::default() };
        let engine = Blocking::new(nodes, wanted, options);
        let memory = engine.engine.transport().clone();
        memory.0.borrow_mut().random_reads = g.u64();
        let content = g.bytes(20_000);
        let id = BlobId(bytes(g.u64(), 16).try_into().unwrap());
        let small = content.len() <= options.small;
        let used = wanted.on(nodes, small);

        // Some nodes are down while it is written.
        let missed = g.below(used.shards() - used.quorum() + 1);
        for _ in 0..missed {
            let node = format!("n{}", 1 + g.below(nodes));
            memory.0.borrow_mut().down.insert(node);
        }
        let mut source = &content[..];
        let mut body = Body { source: &mut source, piece: 1 + g.size(5000) };
        let info = engine.runtime.block_on(engine.engine.put(id, &mut body)).unwrap();
        assert_eq!(info, BlobInfo { size: content.len() as u64, md5: Md5::digest(&content) });
        assert!(memory.count(id) >= used.shards() - missed);
        let missing = used.shards() - memory.count(id);
        memory.0.borrow_mut().down.clear();

        // And others are lost, damaged, or moved after that.
        let mut order: Vec<usize> = (0..used.shards()).collect();
        for n in 0..order.len() {
            let other = g.below(order.len());
            order.swap(n, other);
        }
        let loss = usize::from(used.parity) - missing.min(used.parity.into());
        for index in order.iter().take(g.below(loss + 1)) {
            match g.below(3) {
                0 => memory.remove(id, *index as u8),
                1 => memory.move_to(id, *index as u8, &format!("n{}", 1 + g.below(nodes))),
                _ => {
                    let at = g.u64() as usize;
                    memory.change(id, *index as u8, |file| {
                        let len = file.len();
                        file[at % len] ^= 1;
                    });
                }
            }
        }
        for _ in 0..3 {
            let start = g.below(content.len() + 1);
            let end = start + g.size(content.len() + 10);
            let want = &content[start..end.min(content.len())];
            assert!(engine.read(id, start as u64, end as u64).unwrap() == want, "{start}..{end}");
        }
        assert_eq!(engine.runtime.block_on(engine.engine.stat(id)), Ok(info));
        engine.runtime.block_on(engine.engine.delete(id));
        assert_eq!(memory.count(id), 0);
        assert_eq!(engine.read(id, 0, 1), Err(Error::NotFound));
    });
}

#[test]
fn a_blob_on_nodes_that_are_down_is_not_reported_as_gone() {
    let mut engine = Blocking::new(4, layout(2, 2), Options::default());
    let id = BlobId([7; 16]);
    contract::Engine::put(&mut engine, id, &mut &[1; 1000][..]).unwrap();
    let memory = engine.engine.transport().clone();
    memory.0.borrow_mut().down = (0..3).map(|n| holder(&engine.engine, id, n)).collect();
    assert_eq!(engine.read(id, 0, 1), Err(Error::NotEnoughShards));
    assert_eq!(contract::Engine::stat(&mut engine, id), Err(Error::NotEnoughShards));
}

#[test]
fn a_cluster_without_nodes_stores_nothing() {
    let mut engine = Blocking::new(0, Layout::SINGLE, Options::default());
    let id = BlobId([7; 16]);
    assert_eq!(contract::Engine::put(&mut engine, id, &mut &[1; 10][..]), Err(Error::NoQuorum));
    assert_eq!(engine.read(id, 0, 1), Err(Error::NotFound));
}
