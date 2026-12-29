//! Once warm, no request for a shard allocates: not in the HTTP server, not in
//! the store, not in the runtime.
//!
//! The list of all shards, which the healer asks for once an hour, allocates
//! once for each of the 256 directories it opens, however many shards there are.
#![allow(clippy::unwrap_used, clippy::arithmetic_side_effects, clippy::indexing_slicing)]

mod common;

use common::{Node, shard};
use gio_test::alloc::{Counting, total};

#[global_allocator]
static ALLOC: Counting = Counting;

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
}
