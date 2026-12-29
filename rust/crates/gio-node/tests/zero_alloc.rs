//! Once warm, no request for a shard or a blob allocates: not in the HTTP server,
//! not in the engine or the connections between nodes, not in the store, not in
//! the runtime.
//!
//! The list of all shards, which the healer asks for once an hour, allocates
//! once for each of the 256 directories it opens, however many shards there are.
#![allow(clippy::unwrap_used, clippy::arithmetic_side_effects, clippy::indexing_slicing)]

mod common;

use common::{Node, join, shard};
use gio_test::alloc::{Counting, total};
use gio_test::data::bytes;

#[global_allocator]
static ALLOC: Counting = Counting;

// One test, because the count is of the whole process.
#[test]
fn requests_do_not_allocate_once_warm() {
    let node = Node::start(|_| {});
    let (small, large) = (shard(1000), shard(1 << 20));
    let paths: Vec<_> =
        (0..4).map(|n| format!("/_gio/v1/shard/0{n}0102030405060708090a0b0c0d0e0f/0")).collect();
    let blob = paths[3].rsplit_once('/').unwrap().0;
    kinetio::Runtime::new().unwrap().block_on(async {
        let mut client = node.connect().await;
        let mut buf = Vec::with_capacity(2 << 20);
        let mut round = async || {
            for (path, file) in [(&paths[0], &small), (&paths[1], &large)] {
                assert_eq!(client.put(path, file, &mut buf).await, 200);
                for (range, status) in
                    [("", 200), ("range: bytes=-64\r\n", 206), ("range: bytes=9-99\r\n", 206)]
                {
                    buf.clear();
                    assert_eq!(client.send("GET", path, range, &mut buf).await, status);
                }
                assert_eq!(client.send("HEAD", path, "", &mut buf).await, 200);
            }
            assert_eq!(client.put(&paths[3], &small, &mut buf).await, 200);
            for (method, path, status) in [
                ("GET", blob, 200),
                ("DELETE", &paths[3][..], 204),
                ("DELETE", blob, 204),
                ("GET", &paths[3][..], 404),
                ("GET", "/_gio/v1/none", 404),
            ] {
                buf.clear();
                assert_eq!(client.send(method, path, "", &mut buf).await, status, "{method} {path}");
            }
        };
        for _ in 0..20 {
            round().await;
        }
        let before = total();
        for _ in 0..50 {
            round().await;
        }
        assert_eq!(total() - before, 0, "allocations in 50 rounds");
        assert!(before > 0);
    });
    drop(node);
    blobs();
}

/// Stores and reads blobs over four nodes, also with a shard of each missing.
fn blobs() {
    let nodes: Vec<_> = (0..4).map(|_| Node::start(|_| {})).collect();
    let blobs = [100, 60_000, 400_000, (3 << 20) + 1].map(|size| bytes(size as u64, size));
    kinetio::Runtime::new().unwrap().block_on(async {
        join(&nodes, 2, 1).await;
        let mut clients = Vec::new();
        for node in &nodes {
            clients.push(node.connect().await);
        }
        let mut buf = Vec::with_capacity(8 << 20);
        let id = |n| format!("0{n}0102030405060708090a0b0c0d0e0f");
        let paths: Vec<_> = (0..4)
            .map(|n| (format!("/_gio/v1/blob/{}", id(n)), format!("/_gio/v1/shard/{}/0", id(n))))
            .collect();
        let mut round = async || {
            for (blob, (path, first)) in blobs.iter().zip(&paths) {
                assert_eq!(clients[0].put(path, blob, &mut buf).await, 200);
                for lost in [false, true] {
                    if lost {
                        for client in &mut clients {
                            assert_eq!(client.send("DELETE", first, "", &mut buf).await, 204);
                        }
                    }
                    for (range, status) in [("", 200), ("range: bytes=50-70\r\n", 206)] {
                        buf.clear();
                        assert_eq!(clients[0].send("GET", path, range, &mut buf).await, status);
                        assert!(buf[..] == if range.is_empty() { &blob[..] } else { &blob[50..71] }[..]);
                    }
                    buf.clear();
                    assert_eq!(clients[0].send("HEAD", path, "", &mut buf).await, 200);
                }
                assert_eq!(clients[0].send("DELETE", path, "", &mut buf).await, 204);
                assert_eq!(clients[0].send("GET", path, "", &mut buf).await, 404);
            }
        };
        // How many shards a node handles at the same moment depends on timing,
        // and each has buffers of its own. So being warm takes a while, but one
        // allocation per request, or per hundred, would never go away.
        let mut counts = Vec::new();
        while counts.len() < 40 && !counts.ends_with(&[0, 0]) {
            let before = total();
            for _ in 0..10 {
                round().await;
            }
            counts.push(total() - before);
        }
        assert!(counts.ends_with(&[0, 0]), "allocations in 10 rounds each: {counts:?}");
    });
}
