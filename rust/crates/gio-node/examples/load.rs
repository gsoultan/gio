//! Loads a shard store, in Go or in Rust, and prints how fast it answers:
//!
//! `load <host:port> <cluster file> <get|put|part> <shard size> <connections> <seconds>`
//!
//! `part` reads 64 KiB from the middle of a shard, as a range request does.
//! `scripts/bench-shards.sh` runs it against both.
#![allow(clippy::unwrap_used, clippy::expect_used, clippy::arithmetic_side_effects, clippy::indexing_slicing)]

#[path = "../tests/common/mod.rs"]
mod common;

use std::path::Path;
use std::rc::Rc;
use std::time::{Duration, Instant};

use common::{Client, shard};
use gio_node::from_cluster_file;
use kinetio_http::client::ClientConn;

/// Shards that are read and overwritten.
const SHARDS: usize = 64;

fn path(n: usize) -> String {
    format!("/_gio/v1/shard/{:02x}0102030405060708090a0b0c0d0e0f/0", n % SHARDS)
}

fn main() {
    let args: Vec<_> = std::env::args().skip(1).collect();
    let [addr, cluster, what, size, connections, seconds] = &args[..] else {
        eprintln!(
            "usage: load <host:port> <cluster file> <get|put|part> <shard size> <connections> <seconds>"
        );
        std::process::exit(2);
    };
    let (host, port) = addr.split_once(':').expect("host:port");
    let port: u16 = port.parse().expect("a port");
    let key = from_cluster_file(Path::new(cluster)).expect("a cluster file");
    let size: usize = size.parse().expect("a size");
    let connections: usize = connections.parse().expect("a number");
    let time = Duration::from_secs(seconds.parse().expect("seconds"));
    let range = if what == "part" { "range: bytes=65536-131071\r\n" } else { "" };

    const CORES: usize = 2;
    let cores = kinetio::Builder::new().workers(CORES).run(|core| {
        let key = key.clone();
        async move {
            let file = Rc::new(shard(size));
            let connect = async || Client {
                conn: ClientConn::connect(host, port, None, Duration::from_secs(5)).await.unwrap(),
                key: key.clone(),
                head: Vec::new(),
            };
            let mut client = connect().await;
            for n in (core..SHARDS).step_by(CORES) {
                assert_eq!(client.put(&path(n), &file, &mut Vec::new()).await, 200);
            }
            kinetio::time::sleep(Duration::from_millis(300)).await;
            let started = Instant::now();
            let mut tasks = Vec::new();
            for c in (core..connections).step_by(CORES) {
                let (mut client, file) = (connect().await, file.clone());
                let puts = what == "put";
                tasks.push(kinetio::spawn(async move {
                    let (mut buf, mut times) = (Vec::with_capacity(size + 4096), Vec::new());
                    let mut n = c;
                    while started.elapsed() < time {
                        let path = path(n);
                        n += connections;
                        let request = Instant::now();
                        let status = if puts {
                            client.put(&path, &file, &mut buf).await
                        } else {
                            buf.clear();
                            client.send("GET", &path, range, &mut buf).await
                        };
                        times.push(request.elapsed());
                        assert!(status == 200 || status == 206, "{status}");
                    }
                    times
                }));
            }
            let mut times = Vec::new();
            for task in tasks {
                times.extend(task.await.unwrap());
            }
            (times, started.elapsed())
        }
    });
    let cores = cores.unwrap();
    let elapsed = cores[0].1.as_secs_f64();
    let mut times: Vec<_> = cores.into_iter().flat_map(|core| core.0).collect();
    times.sort_unstable();
    let moved = if range.is_empty() { size } else { 65536 };
    let rate = times.len() as f64 / elapsed;
    println!(
        "{rate:9.0} requests/s {:7.0} MB/s   p50 {:6.0} us   p99 {:6.0} us",
        rate * moved as f64 / 1e6,
        times[times.len() / 2].as_secs_f64() * 1e6,
        times[times.len() * 99 / 100].as_secs_f64() * 1e6,
    );
}
