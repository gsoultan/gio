//! Repairs of blobs whose shards were lost, damaged and moved, on nodes in
//! memory of which some are down.
#![allow(clippy::unwrap_used, clippy::indexing_slicing, clippy::arithmetic_side_effects)]

mod common;

use std::cell::Cell;
use std::collections::BTreeMap;
use std::num::NonZeroU8;

use common::{Body, Memory, cluster};
use gio_erasure::{Engine, Layout, Options, Repair, rank};
use gio_test::data::bytes;
use gio_test::prop::{Gen, check};
use gio_types::{BlobId, Error};

type Files = BTreeMap<(BlobId, u8, String), Vec<u8>>;

fn layout(data: usize, parity: usize) -> Layout {
    Layout { data: NonZeroU8::new(data as u8).unwrap(), parity: parity as u8 }
}

fn id(seed: u64) -> BlobId {
    BlobId(bytes(seed, 16).try_into().unwrap())
}

/// The names of the nodes in the order of a blob's shards.
fn order(engine: &Engine<Memory>, id: BlobId) -> Vec<String> {
    let cluster = engine.cluster();
    let active = cluster.members.iter().enumerate().filter(|(_, member)| member.active);
    let mut order = Vec::new();
    rank(id, active.map(|(n, member)| (n, &*member.name)), &mut order);
    order.iter().map(|(_, n)| cluster.members[*n].name.to_string()).collect()
}

/// The shard files as they should be on these nodes.
fn placed(files: &Files, order: &[String]) -> Files {
    let place = |((id, index, _), file): (&(BlobId, u8, String), &Vec<u8>)| {
        ((*id, *index, order[usize::from(*index) % order.len()].clone()), file.clone())
    };
    files.iter().map(place).collect()
}

async fn put(engine: &Engine<Memory>, id: BlobId, content: &[u8]) {
    let mut source = content;
    engine.put(id, &mut Body { source: &mut source, piece: 4000 }).await.unwrap();
}

async fn read(engine: &Engine<Memory>, id: BlobId) -> Result<Vec<u8>, Error> {
    let mut blob = engine.open(id).await?;
    let mut out = Vec::new();
    while let Some(piece) = blob.next().await? {
        out.extend_from_slice(piece);
    }
    Ok(out)
}

fn any_node(g: &mut Gen, nodes: usize) -> String {
    format!("n{}", 1 + g.below(nodes))
}

#[test]
fn every_shard_ends_up_where_it_belongs() {
    let moved = Cell::new(0);
    check("repair", if cfg!(miri) { 60 } else { 1500 }, |g| {
        let nodes = 1 + g.below(9);
        let wanted = layout(1 + g.below(6), g.below(4));
        let block = 1 + g.size(3000);
        let options = Options { block, small: g.size(block), ..Options::default() };
        let engine = Engine::new(Memory::default(), cluster(nodes, wanted), options);
        let memory = engine.transport().clone();
        memory.0.borrow_mut().random_reads = g.u64();
        let (id, content) = (id(g.u64()), g.bytes(20_000));
        kinetio::Runtime::new().unwrap().block_on(async {
            put(&engine, id, &content).await;
            let used = wanted.on(nodes, content.len() <= options.small);

            // The nodes change, some shards are lost, and others are in the wrong
            // place, also besides the right one.
            let grown = nodes + g.below(3);
            let mut now = cluster(grown, wanted);
            if grown > 1 {
                now.members[g.below(grown)].active = g.below(2) == 0;
            }
            engine.set_cluster(now);
            let original = memory.0.borrow().files.clone();
            for _ in 0..g.below(usize::from(used.parity) + 1) {
                let index = g.below(used.shards()) as u8;
                memory.remove(id, index);
            }
            let mut strays = 0;
            for _ in 0..g.below(4) {
                let index = g.below(used.shards()) as u8;
                let node = any_node(g, grown);
                let mut state = memory.0.borrow_mut();
                let file =
                    state.files.iter().find(|((_, n, _), _)| *n == index).map(|(_, file)| file.clone());
                if let Some(file) = file {
                    state.files.insert((id, index, node), file);
                    strays += 1;
                }
            }

            let paced = Cell::new(0);
            let (done, result) = engine.repair(id, &async |bytes| paced.set(paced.get() + bytes)).await;
            assert_eq!(result, Ok(()));
            let order = order(&engine, id);
            let want = placed(&original, &order);
            assert!(memory.0.borrow().files == want, "{used:?} {strays} strays");
            moved.set(moved.get() + done.copied + done.rebuilt + done.removed);
            if !content.is_empty() && done.copied + done.rebuilt > 0 {
                assert!(paced.get() > 0);
            }
            // Nothing is left to do.
            assert_eq!(engine.repair(id, &async |_| {}).await, (Repair::default(), Ok(())));
            assert!(read(&engine, id).await.unwrap() == content);
        });
    });
    assert!(moved.get() > 50, "{}", moved.get());
}

/// What a repair cannot finish does no harm, and a later one does finish.
#[test]
fn a_repair_while_nodes_are_down_makes_nothing_worse() {
    check("repair with nodes down", if cfg!(miri) { 60 } else { 1500 }, |g| {
        let nodes = 2 + g.below(8);
        let wanted = layout(1 + g.below(5), 1 + g.below(3));
        let options = Options { block: 1 + g.size(3000), small: 0, ..Options::default() };
        let engine = Engine::new(Memory::default(), cluster(nodes, wanted), options);
        let memory = engine.transport().clone();
        let (id, content) = (id(g.u64()), g.bytes(20_000));
        kinetio::Runtime::new().unwrap().block_on(async {
            put(&engine, id, &content).await;
            let original = memory.0.borrow().files.clone();
            // Damage, up to what the blob can take.
            for index in 0..g.below(usize::from(wanted.on(nodes, false).parity) + 1) {
                match g.below(3) {
                    0 => memory.remove(id, index as u8),
                    1 => memory.move_to(id, index as u8, &any_node(g, nodes)),
                    // Found on its way to another node, not where it belongs.
                    _ => {
                        memory.move_to(id, index as u8, &any_node(g, nodes));
                        memory.change(id, index as u8, |file| file[0] ^= 1);
                    }
                }
            }
            let before = memory.0.borrow().files.clone();
            let down: Vec<_> = (0..1 + g.below(3)).map(|_| any_node(g, nodes)).collect();
            memory.0.borrow_mut().down.extend(down.iter().cloned());
            let (done, result) = engine.repair(id, &async |_| {}).await;
            let after = memory.0.borrow().files.clone();
            let order = order(&engine, id);
            for ((id, index, node), file) in &before {
                let kept = after.get(&(*id, *index, node.clone())) == Some(file);
                let good = after.get(&(*id, *index, order[usize::from(*index) % order.len()].clone()));
                let want = original.iter().find(|((_, n, _), _)| n == index).map(|(_, file)| file);
                assert!(kept || good == want, "shard {index} on {node} is gone");
            }
            if result.is_ok() {
                let waits = order.iter().take(original.len()).any(|node| down.contains(node));
                assert!(!waits || done.removed == 0, "{done:?}");
            }

            memory.0.borrow_mut().down.clear();
            let (_, result) = engine.repair(id, &async |_| {}).await;
            assert_eq!(result, Ok(()));
            let (after, want) = (memory.0.borrow().files.clone(), placed(&original, &order));
            assert!(after.keys().eq(want.keys()));
            for (key, file) in &after {
                // A shard that is damaged where it belongs is for the scrubber to
                // find.
                assert!(want.get(key) == Some(file) || before.get(key) == Some(file), "{key:?}");
            }
            assert!(read(&engine, id).await.unwrap() == content);
        });
    });
}

#[test]
fn blobs_that_are_gone_or_out_of_reach() {
    kinetio::Runtime::new().unwrap().block_on(async {
        let engine = Engine::new(Memory::default(), cluster(4, layout(2, 1)), Options::default());
        let memory = engine.transport().clone();
        let pace = async |_| {};
        let none = Repair::default();
        assert_eq!(engine.repair(id(1), &pace).await, (none, Err(Error::NotFound)));
        put(&engine, id(1), &bytes(1, 300_000)).await;
        memory.remove(id(1), 0);
        memory.remove(id(1), 1);
        assert_eq!(engine.repair(id(1), &pace).await, (none, Err(Error::NotEnoughShards)));
        memory.0.borrow_mut().files.clear();
        memory.0.borrow_mut().down.insert("n1".into());
        assert_eq!(engine.repair(id(1), &pace).await, (none, Err(Error::NotEnoughShards)));
        engine.set_cluster(cluster(0, layout(2, 1)));
        assert_eq!(engine.repair(id(1), &pace).await, (none, Err(Error::NoQuorum)));
    });
}

#[test]
fn a_new_layout_makes_a_new_blob() {
    kinetio::Runtime::new().unwrap().block_on(async {
        let engine = Engine::new(Memory::default(), cluster(3, layout(2, 1)), Options::default());
        let memory = engine.transport().clone();
        let pace = async |_| {};
        for (n, size) in [0, 100, 100_000, 200_000, (5 << 20) + 3].into_iter().enumerate() {
            let (old, content) = (id(n as u64), bytes(n as u64, size));
            engine.set_cluster(cluster(3, layout(2, 1)));
            put(&engine, old, &content).await;
            assert_eq!(engine.relayout(old, &pace).await, Ok(None));
            engine.set_cluster(cluster(3, layout(1, 1)));
            let new = engine.relayout(old, &pace).await.unwrap();
            // Small blobs are mirrored either way.
            assert_eq!(new.is_some(), size > 128 << 10, "{size}");
            if let Some(new) = new {
                assert_eq!((memory.count(old), memory.count(new)), (3, 2));
                assert_eq!(engine.stat(new).await, engine.stat(old).await);
                assert!(read(&engine, new).await.unwrap() == content);
                assert_eq!(engine.relayout(new, &pace).await, Ok(None));
            }
        }
        assert_eq!(engine.relayout(id(99), &pace).await, Err(Error::NotFound));
        // Half of it cannot be read: nothing is stored.
        let before = memory.0.borrow().files.len();
        engine.set_cluster(cluster(3, layout(2, 1)));
        put(&engine, id(7), &bytes(7, 3 << 20)).await;
        for index in 0..2 {
            memory.change(id(7), index, |file| {
                let at = file.len() * 3 / 4;
                file[at] ^= 1;
            });
        }
        engine.set_cluster(cluster(3, layout(1, 1)));
        assert_eq!(engine.relayout(id(7), &pace).await, Err(Error::NotEnoughShards));
        assert_eq!(memory.0.borrow().files.len(), before + 3);
    });
}
