//! The internal API as another node sees it.
#![allow(clippy::unwrap_used, clippy::arithmetic_side_effects, clippy::indexing_slicing)]

mod common;

use std::io::Write;
use std::net::TcpStream;
use std::path::Path;
use std::time::{Duration, Instant};
use std::{fs, io};

use common::{Node, shard};

const BLOB: &str = "/_gio/v1/shard/000102030405060708090a0b0c0d0e0f";

fn path(index: u32) -> String {
    format!("{BLOB}/{index}")
}

fn run(work: impl Future<Output = ()>) {
    kinetio::Runtime::new().unwrap().block_on(work);
}

fn files(dir: &Path) -> usize {
    fs::read_dir(dir).unwrap().count()
}

#[test]
fn shards_come_back_whole_and_in_part() {
    let node = Node::start(|_| {});
    run(async {
        let mut client = node.connect().await;
        let mut buf = Vec::new();
        for size in [0, 1, 1000, 65_000, 3 << 20] {
            let file = shard(size);
            assert_eq!(client.put(&path(0), &file, &mut buf).await, 200);
            let len = file.len();
            let mut check = async |range: &str, status: u16, want: &[u8], content_range: &str| {
                let (mut body, mut seen) = (Vec::new(), String::new());
                let header = if range.is_empty() { String::new() } else { format!("range: {range}\r\n") };
                let got = client
                    .send_with("GET", &path(0), &header, &mut body, |name, value| match name {
                        "content-range" => value.clone_into(&mut seen),
                        "content-length" => assert_eq!(value, want.len().to_string()),
                        "content-type" => assert_eq!(value, "application/octet-stream"),
                        _ => {}
                    })
                    .await;
                assert_eq!((got, &seen[..]), (status, content_range), "{range} of {len}");
                assert!(body == want, "{range} of {len}");
            };
            check("", 200, &file, "").await;
            check("bytes=-64", 206, &file[len - 64..], &format!("bytes {}-{}/{len}", len - 64, len - 1))
                .await;
            check("bytes=5-9", 206, &file[5..10], &format!("bytes 5-9/{len}")).await;
            check("bytes=60-", 206, &file[60..], &format!("bytes 60-{}/{len}", len - 1)).await;
            check(&format!("bytes={len}-"), 416, b"", &format!("bytes */{len}")).await;

            let mut length = String::new();
            let status = client
                .send_with("HEAD", &path(0), "", &mut Vec::new(), |name, value| {
                    if name == "content-length" {
                        value.clone_into(&mut length);
                    }
                })
                .await;
            assert_eq!((status, length), (200, len.to_string()));
        }
    });
}

#[test]
fn shards_are_listed_and_deleted() {
    let node = Node::start(|_| {});
    run(async {
        let mut client = node.connect().await;
        let mut buf = Vec::new();
        let other = "/_gio/v1/shard/ff0102030405060708090a0b0c0d0e0f/0";
        client.put(&path(0), &shard(10), &mut buf).await;
        client.put(other, &shard(20), &mut buf).await;

        let mut send = async |method, path: &str| {
            let mut body = Vec::new();
            let status = client.send(method, path, "", &mut body).await;
            (status, String::from_utf8(body).unwrap())
        };
        assert_eq!(send("GET", BLOB).await, (200, "[0]\n".into()));
        let (status, list) = send("GET", "/_gio/v1/shards").await;
        let mut lines: Vec<_> = list.lines().map(|line| line.rsplit_once(' ').unwrap().0).collect();
        lines.sort_unstable();
        let want = [
            format!("000102030405060708090a0b0c0d0e0f 0 1 {}", shard(10).len()),
            format!("ff0102030405060708090a0b0c0d0e0f 0 1 {}", shard(20).len()),
        ];
        assert_eq!((status, lines), (200, want.iter().map(|line| &line[..]).collect()));

        assert_eq!(send("DELETE", &path(0)).await, (204, String::new()));
        assert_eq!(send("GET", &path(0)).await, (404, "blob not found\n".into()));
        assert_eq!(send("GET", BLOB).await, (200, "[]\n".into()));
        assert_eq!(send("DELETE", other.rsplit_once('/').unwrap().0).await.0, 204);
        // Deleting what is not there is no error.
        assert_eq!(send("DELETE", BLOB).await.0, 204);
        assert_eq!(send("GET", "/_gio/v1/shards").await, (200, String::new()));
    });
}

#[test]
fn bad_requests_are_refused() {
    let node = Node::start(|_| {});
    run(async {
        let mut client = node.connect().await;
        for (method, path, status) in [
            ("GET", "/_gio/v1/shard/xyz/0", 400),
            ("GET", "/_gio/v1/shard/000102030405060708090a0b0c0d0e0f/x", 400),
            ("GET", "/_gio/v1/shard/000102030405060708090a0b0c0d0e0f/256", 400),
            ("GET", "/", 404),
            ("GET", "/_gio/v1/other", 404),
            ("POST", "/_gio/v1/shards", 405),
            ("DELETE", "/_gio/v1/shards", 405),
        ] {
            assert_eq!(client.send(method, path, "", &mut Vec::new()).await, status, "{method} {path}");
        }

        // A file that is no shard, one cut short, and one under a wrong index.
        let good = shard(1000);
        let mut buf = Vec::new();
        for (index, bad) in [(0, &b"short"[..]), (0, &good[..500]), (0, &good[1..]), (1, &good[..])] {
            let mut client = node.connect().await;
            assert_eq!(client.put(&path(index), bad, &mut buf).await, 400);
        }
        assert_eq!(node.connect().await.send("GET", BLOB, "", &mut Vec::new()).await, 200);
        assert_eq!(files(&node.dir.join("shards/00")), 0);
        assert_eq!(files(&node.dir.join("tmp")), 0);
    });
}

#[test]
fn only_signed_requests_get_in() {
    let node = Node::start(|_| {});
    run(async {
        let mut client = node.connect().await;
        let mut status = async |head: String| {
            client.head.clear();
            client.head.extend_from_slice(head.as_bytes());
            let response = client.conn.start(&mut client.head, false, |_, _| {}).await.unwrap();
            while client.conn.read_body(&mut Vec::new()).await.unwrap() > 0 {}
            response.status.as_u16()
        };
        let get = |more: &str| format!("GET {BLOB} HTTP/1.1\r\nhost: t\r\n{more}\r\n");
        assert_eq!(status(get("")).await, 403);
        assert_eq!(status(get("x-gio-auth: 1 2\r\n")).await, 403);
        let mut signer = node.connect().await;
        signer.head("GET", "/_gio/v1/shards");
        let head = String::from_utf8(signer.head.clone()).unwrap();
        assert_eq!(status(format!("{head}\r\n")).await, 200);
        // The signature of another path.
        assert_eq!(status(head.replace("/_gio/v1/shards", BLOB) + "\r\n").await, 403);
    });
}

/// Waits for `done`, because the server notices later than the client.
fn wait(done: impl Fn() -> bool) {
    let started = Instant::now();
    while !done() {
        assert!(started.elapsed() < Duration::from_secs(10));
        std::thread::sleep(Duration::from_millis(5));
    }
}

#[test]
fn an_upload_that_is_cut_off_leaves_nothing() {
    let node = Node::start(|_| {});
    let mut head = Vec::new();
    run(async {
        let mut client = node.connect().await;
        client.head("PUT", &path(0));
        write!(client.head, "content-length: 100000\r\n\r\n").unwrap();
        head.clone_from(&client.head);
    });
    let mut stream = TcpStream::connect(node.addr).unwrap();
    stream.write_all(&head).unwrap();
    stream.write_all(&[1; 5000]).unwrap();
    wait(|| files(&node.dir.join("tmp")) == 1);
    drop(stream);
    wait(|| files(&node.dir.join("tmp")) == 0);
    assert_eq!(files(&node.dir.join("shards/00")), 0);
}

#[test]
fn a_second_node_is_kept_out() {
    let node = Node::start(|_| {});
    let taken = |data: &Path, addr| {
        let options = gio_node::Options {
            data: gio_node::Data::Cluster(data.to_owned()),
            addrs: vec![gio_node::Addr::Tcp(addr)],
            metrics_addr: None,
            cores: 1,
            memory: 0,
            scrub_interval: Duration::ZERO,
            scrub_rate: 0,
            heal_rate: 0,
            store: gio_store::Options::default(),
            log: gio_obs::log::Logger::stderr(gio_obs::log::Level::Error),
        };
        let key = gio_crypto::HmacKey::new(common::SECRET);
        gio_node::serve(options, &key, &kinetio_http::Shutdown::new(), |_| panic!("served")).unwrap_err()
    };
    let same_dir = taken(&node.dir, ([127, 0, 0, 1], 0).into());
    assert!(same_dir.to_string().contains(node.dir.to_str().unwrap()), "{same_dir}");
    let other = node.dir.with_extension("other");
    let same_addr = taken(&other, node.addr);
    let _ = fs::remove_dir_all(other);
    assert_eq!(same_addr.kind(), io::ErrorKind::AddrInUse);
}

#[test]
fn metrics_and_scrub() {
    let metrics = {
        let free = std::net::TcpListener::bind("127.0.0.1:0").unwrap();
        free.local_addr().unwrap()
    };
    let node = Node::start(|options| {
        options.metrics_addr = Some(metrics);
        options.scrub_interval = Duration::from_millis(100);
        options.log = gio_obs::log::Logger::stderr(gio_obs::log::Level::Error);
    });
    run(async {
        let mut client = node.connect().await;
        assert_eq!(client.put(&path(0), &shard(5000), &mut Vec::new()).await, 200);
    });
    let file = node.dir.join("shards/00/000102030405060708090a0b0c0d0e0f.0.1");
    let mut bytes = fs::read(&file).unwrap();
    bytes[50] ^= 1;
    fs::write(&file, bytes).unwrap();
    wait(|| files(&node.dir.join("corrupt")) == 1);
    assert!(!file.exists());

    let mut stream = TcpStream::connect(metrics).unwrap();
    stream.write_all(b"GET /metrics HTTP/1.1\r\nhost: t\r\nconnection: close\r\n\r\n").unwrap();
    let page = io::read_to_string(stream).unwrap();
    assert!(page.contains("gio_shard_requests_total{op=\"put\",result=\"ok\"} 1\n"), "{page}");
    assert!(page.contains("gio_shard_bytes_total{direction=\"written\"}"), "{page}");
}
