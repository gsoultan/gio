//! Passes over clusters in memory, with every kind of damage.
#![allow(clippy::unwrap_used, clippy::indexing_slicing, clippy::arithmetic_side_effects)]

#[path = "../../gio-erasure/tests/common/mod.rs"]
mod common;

use std::cell::RefCell;
use std::collections::{BTreeMap, BTreeSet};
use std::num::NonZeroU8;
use std::path::PathBuf;
use std::sync::atomic::{AtomicU32, Ordering::Relaxed};

use common::{Body, Memory, cluster};
use gio_cluster::{Pass, Progress, References};
use gio_erasure::{Engine, Layout, Options, rank};
use gio_store::{Metrics, Shared, Store};
use gio_test::data::bytes;
use gio_test::prop::check;
use gio_types::{BlobId, Error};

const NOW: u64 = 1_000_000;
const CUTOFF: u64 = NOW - 3600;

struct Dir(PathBuf);

impl Dir {
    fn new() -> Self {
        static NEXT: AtomicU32 = AtomicU32::new(0);
        let name = format!("gio-cluster-{}-{}", std::process::id(), NEXT.fetch_add(1, Relaxed));
        Self(std::env::temp_dir().join(name))
    }

    fn store(&self) -> Store {
        Store::new(Shared::open(&self.0, gio_store::Options { sync: false }, Metrics::default()).unwrap())
    }
}

impl Drop for Dir {
    fn drop(&mut self) {
        let _ = std::fs::remove_dir_all(&self.0);
    }
}

fn layout(data: usize, parity: usize) -> Layout {
    Layout { data: NonZeroU8::new(data as u8).unwrap(), parity: parity as u8 }
}

fn id(seed: u64) -> BlobId {
    BlobId(bytes(seed, 16).try_into().unwrap())
}

async fn put(engine: &Engine<Memory>, id: BlobId, size: usize) {
    let content = bytes(7, size);
    engine.put(id, &mut Body { source: &mut &content[..], piece: 4000 }).await.unwrap();
}

/// Where the shards of the blobs should be, by node.
fn places(
    engine: &Engine<Memory>,
    blobs: &BTreeSet<BlobId>,
    all: &BTreeMap<BlobId, usize>,
) -> BTreeSet<(BlobId, u8, String)> {
    let (cluster, mut order, mut out) = (engine.cluster(), Vec::new(), BTreeSet::new());
    for id in blobs {
        let active = cluster.members.iter().enumerate().filter(|(_, member)| member.active);
        rank(*id, active.map(|(n, member)| (n, &*member.name)), &mut order);
        for index in 0..all[id] {
            let node = cluster.members[order[index % order.len()].1].name.to_string();
            out.insert((*id, index as u8, node));
        }
    }
    out
}

async fn run(
    engine: &Engine<Memory>,
    store: &Store,
    referenced: &BTreeSet<BlobId>,
) -> (Progress, BTreeMap<BlobId, Error>) {
    let mut references = References::new(store);
    for id in referenced {
        // Parts and versions may refer to the same one.
        references.add(&[id.0, id.0].concat()).await.unwrap();
    }
    let failed = RefCell::new(BTreeMap::new());
    let pass = Pass::new(engine, store, CUTOFF);
    let record = |id, err| {
        failed.borrow_mut().insert(id, err);
    };
    pass.run(references, &async |_| {}, &record).await.unwrap();
    let progress = pass.progress();
    assert_eq!(progress.waiting.get(), 0);
    assert_eq!(progress.blobs.get(), referenced.len() as u64);
    let failures = progress.failed.get() + progress.missing.get();
    assert_eq!(failures, failed.borrow().len() as u64);
    let all = Progress {
        blobs: progress.blobs.clone(),
        waiting: progress.waiting.clone(),
        copied: progress.copied.clone(),
        rebuilt: progress.rebuilt.clone(),
        removed: progress.removed.clone(),
        failed: progress.failed.clone(),
        missing: progress.missing.clone(),
        collected: progress.collected.clone(),
        nodes: Vec::new(),
    };
    (all, failed.take())
}

#[test]
fn a_pass_puts_everything_right() {
    let dir = Dir::new();
    check("pass", 150, |g| {
        let nodes = 2 + g.below(7);
        let wanted = layout(1 + g.below(4), 1 + g.below(2));
        let options = Options { block: 1 + g.size(3000), small: 500, ..Options::default() };
        let engine = Engine::new(Memory::default(), cluster(nodes, wanted), options);
        let memory = engine.transport().clone();
        memory.0.borrow_mut().random_reads = g.u64();
        let count = g.below(40);
        kinetio::Runtime::new().unwrap().block_on(async {
            let store = dir.store();
            let (mut referenced, mut kept, mut lost) = (BTreeSet::new(), BTreeSet::new(), BTreeSet::new());
            let (mut shards, mut garbage) = (BTreeMap::new(), 0);
            for _ in 0..count {
                let id = id(g.u64());
                if shards.contains_key(&id) {
                    continue;
                }
                put(&engine, id, g.size(8000)).await;
                let total = memory.count(id);
                shards.insert(id, total);
                match g.below(6) {
                    // Nothing refers to it, or not yet.
                    0 => garbage += 1,
                    1 => {
                        memory.0.borrow_mut().times.insert(id, CUTOFF + g.below(2) as u64);
                        kept.insert(id);
                    }
                    2 => {
                        memory.0.borrow_mut().files.retain(|(other, ..), _| *other != id);
                        referenced.insert(id);
                        lost.insert(id);
                    }
                    _ => {
                        referenced.insert(id);
                        for index in 0..g.below(total) {
                            let node = format!("n{}", 1 + g.below(nodes));
                            match g.below(4) {
                                // At most one is gone.
                                0 if index == 0 => memory.remove(id, 0),
                                1 => memory.move_to(id, index as u8, &node),
                                _ => {}
                            }
                        }
                    }
                }
            }
            let original = memory.0.borrow().files.clone();
            let grown = nodes + g.below(3);
            let mut now = cluster(grown, wanted);
            now.members[g.below(grown)].active = g.below(2) == 0;
            engine.set_cluster(now);

            let (progress, failed) = run(&engine, &store, &referenced).await;
            assert!(failed.keys().eq(&lost) && failed.values().all(|err| *err == Error::NotFound));
            assert_eq!((progress.failed.get(), progress.collected.get()), (0, garbage));
            let good = referenced.difference(&lost).copied().collect();
            let mut want = places(&engine, &good, &shards);
            want.extend(original.keys().filter(|(id, ..)| kept.contains(id)).cloned());
            let after: BTreeSet<_> = memory.0.borrow().files.keys().cloned().collect();
            assert_eq!(after, want);

            // The next has nothing to do.
            let (progress, failed) = run(&engine, &store, &referenced).await;
            assert!(failed.keys().eq(&lost));
            let work = [progress.copied, progress.rebuilt, progress.removed, progress.collected];
            assert!(work.iter().all(|number| number.get() == 0), "{work:?}");
        });
    });
}

#[test]
fn nothing_is_concluded_from_nodes_that_are_down() {
    kinetio::Runtime::new().unwrap().block_on(async {
        let dir = Dir::new();
        let store = dir.store();
        let engine = Engine::new(Memory::default(), cluster(4, layout(2, 1)), Options::default());
        let memory = engine.transport().clone();
        let ids: BTreeSet<_> = (0..30).map(id).collect();
        for id in &ids {
            put(&engine, *id, 200_000).await;
        }
        let before = memory.0.borrow().files.clone();
        memory.0.borrow_mut().down.insert("n2".into());

        // What the node has is not missed, as far as nobody else should have it.
        let pass = Pass::new(&engine, &store, CUTOFF);
        let mut references = References::new(&store);
        for id in &ids {
            references.add(&id.0).await.unwrap();
        }
        pass.run(references, &async |_| {}, &|_, _| panic!()).await.unwrap();
        assert!(memory.0.borrow().files == before);
        let down: Vec<_> = pass.progress().nodes.iter().map(|node| node.down.get()).collect();
        assert_eq!(down, [false, true, false, false]);
        for node in &pass.progress().nodes {
            let name = node.name.to_string();
            let holds = before.keys().filter(|(.., holder)| *holder == name).count() as u64;
            assert_eq!(node.blobs.get(), if node.down.get() { 0 } else { holds });
        }

        // With two of three shards out of reach a blob is not lost, but nothing
        // can be done either.
        memory.0.borrow_mut().down.extend(["n1".into(), "n3".into()]);
        let (progress, failed) = run(&engine, &store, &ids).await;
        assert!(progress.failed.get() > 0 && progress.missing.get() == 0);
        assert!(failed.values().all(|err| *err == Error::NotEnoughShards));
        assert!(memory.0.borrow().files == before);
    });
}

#[test]
fn a_node_that_is_emptied_loses_its_shards() {
    kinetio::Runtime::new().unwrap().block_on(async {
        let dir = Dir::new();
        let store = dir.store();
        let mut nodes = cluster(4, layout(2, 1));
        let engine = Engine::new(Memory::default(), nodes.clone(), Options::default());
        let memory = engine.transport().clone();
        let ids: BTreeSet<_> = (0..30).map(id).collect();
        for id in &ids {
            put(&engine, *id, 200_000).await;
        }
        nodes.members[3].active = false;
        engine.set_cluster(nodes);
        let (progress, _) = run(&engine, &store, &ids).await;
        let (copied, removed) = (progress.copied.get(), progress.removed.get());
        assert!(copied > 10 && removed == copied && progress.rebuilt.get() == 0);
        assert!(!memory.0.borrow().files.keys().any(|(.., node)| node == "n4"));
    });
}

/// More than is kept in memory.
#[test]
fn lists_of_any_length() {
    kinetio::Runtime::new().unwrap().block_on(async {
        let dir = Dir::new();
        let store = dir.store();
        let engine = Engine::new(Memory::default(), cluster(3, layout(2, 1)), Options::default());
        // A block has 256.
        let count = 3_000u32;
        // All in one part, so that it does not fit.
        let blob = |n: u32| {
            let mut id = [9; 16];
            id[1..5].copy_from_slice(&n.wrapping_mul(0x9E37_79B1).to_be_bytes());
            BlobId(id)
        };
        let ids: BTreeSet<_> = (0..count).map(blob).collect();
        let (progress, failed) = run(&engine, &store, &ids).await;
        assert_eq!(progress.missing.get(), u64::from(count));
        assert!(failed.keys().eq(&ids));
        // As garbage.
        let count = 1000;
        for id in ids.iter().take(count) {
            put(&engine, *id, 1).await;
        }
        let (progress, _) = run(&engine, &store, &BTreeSet::new()).await;
        assert_eq!(progress.collected.get(), count as u64);
        assert_eq!(engine.transport().0.borrow().files.len(), 0);
        assert_eq!(std::fs::read_dir(dir.0.join("tmp")).unwrap().count(), 0);

        let mut references = References::new(&store);
        assert_eq!(references.add(&[1; 17]).await, Err(Error::Corrupt));
    });
}
