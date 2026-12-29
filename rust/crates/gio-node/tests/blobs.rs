//! The blob API, of a cluster and of a single node.
#![allow(clippy::unwrap_used, clippy::arithmetic_side_effects, clippy::indexing_slicing)]

mod common;

use std::io::{Read, Write};
use std::path::PathBuf;
use std::time::Duration;

use common::{Client, Node, SECRET, join};
use gio_crypto::{HmacKey, Md5};
use gio_node::{Addr, Data};
use gio_test::contract;
use gio_test::data::{bytes, hex};
use gio_types::{BlobId, BlobInfo, Error};
use kinetio_http::client::ClientConn;

fn path(id: BlobId) -> String {
    format!("/_gio/v1/blob/{}", hex(&id.0))
}

type Headers = Vec<(String, String)>;

/// The engine behind the API of one node, as the gateway sees it.
struct Remote {
    runtime: kinetio::Runtime,
    client: Client,
    socket: PathBuf,
}

async fn connect(socket: &PathBuf) -> Client {
    let conn = ClientConn::connect_unix(socket, Duration::from_secs(5)).await.unwrap();
    Client { conn, key: HmacKey::new(SECRET), head: Vec::new() }
}

impl Remote {
    fn new(socket: PathBuf) -> Self {
        let runtime = kinetio::Runtime::new().unwrap();
        let client = runtime.block_on(connect(&socket));
        Self { runtime, client, socket }
    }

    fn info(headers: &[(String, String)]) -> BlobInfo {
        let find = |name: &str| headers.iter().find(|(n, _)| n == name).unwrap().1.clone();
        let md5 = gio_types::hex::decode(find("x-gio-blob-md5").as_bytes()).unwrap();
        BlobInfo { size: find("x-gio-blob-size").parse().unwrap(), md5 }
    }

    fn send(&mut self, method: &str, id: BlobId, head: &str) -> Result<(u16, Headers, Vec<u8>), Error> {
        let (mut headers, mut body) = (Vec::new(), Vec::new());
        let status = self.runtime.block_on(self.client.send_with(
            method,
            &path(id),
            head,
            &mut body,
            |name, value| headers.push((name.to_owned(), value.to_owned())),
        ));
        let missing = headers.contains(&("x-gio-error".to_owned(), "blob-not-found".to_owned()));
        assert_eq!(status == 404, missing);
        if missing { Err(Error::NotFound) } else { Ok((status, headers, body)) }
    }
}

impl contract::Engine for Remote {
    fn put(&mut self, id: BlobId, source: &mut dyn Read) -> Result<BlobInfo, Error> {
        self.runtime.block_on(async {
            let client = &mut self.client;
            client.head("PUT", &path(id));
            client.head.extend_from_slice(b"transfer-encoding: chunked\r\n\r\n");
            client.conn.send_head(&mut client.head, None).await.unwrap();
            let mut piece = Vec::new();
            loop {
                piece.resize(50_000, 0);
                match source.read(&mut piece) {
                    Ok(0) => break,
                    Ok(n) => {
                        piece.truncate(n);
                        client.conn.send_body(&mut piece).await.unwrap();
                    }
                    Err(_) => {
                        // The gateway cuts the connection when its client leaves.
                        self.client = connect(&self.socket).await;
                        kinetio::time::sleep(Duration::from_millis(50)).await;
                        return Err(Error::Source);
                    }
                }
            }
            let mut headers = Vec::new();
            let on_header = |name: &str, value: &str| headers.push((name.to_owned(), value.to_owned()));
            let status = client.conn.respond(on_header).await.unwrap().status.as_u16();
            assert_eq!(status, 200);
            while client.conn.read_body(&mut piece).await.unwrap() > 0 {}
            Ok(Self::info(&headers))
        })
    }

    fn get(&mut self, id: BlobId, offset: u64, len: Option<u64>) -> Result<Vec<u8>, Error> {
        let range = match len {
            // There is no empty range.
            Some(0) => format!("range: bytes={offset}-{offset}\r\n"),
            Some(len) => format!("range: bytes={offset}-{}\r\n", offset + len - 1),
            None if offset > 0 => format!("range: bytes={offset}-\r\n"),
            None => String::new(),
        };
        let (status, headers, body) = self.send("GET", id, &range)?;
        if status == 416 {
            let (_, size) = headers.iter().find(|(name, _)| name == "content-range").unwrap();
            let size: u64 = size.strip_prefix("bytes */").unwrap().parse().unwrap();
            return if offset > size { Err(Error::OutOfRange) } else { Ok(Vec::new()) };
        }
        assert_eq!(status, if range.is_empty() { 200 } else { 206 });
        Ok(if len == Some(0) { Vec::new() } else { body })
    }

    fn delete(&mut self, id: BlobId) -> Result<(), Error> {
        assert_eq!(self.send("DELETE", id, "")?.0, 204);
        Ok(())
    }

    fn stat(&mut self, id: BlobId) -> Result<BlobInfo, Error> {
        let (status, headers, _) = self.send("HEAD", id, "")?;
        assert_eq!(status, 200);
        let info = Self::info(&headers);
        assert!(headers.contains(&("content-length".to_owned(), info.size.to_string())));
        Ok(info)
    }
}

/// A node that listens on a Unix socket too.
fn start(change: impl FnOnce(&mut gio_node::Options)) -> (Node, PathBuf) {
    let mut socket = PathBuf::new();
    let node = Node::start(|options| {
        let (Data::Cluster(dir) | Data::Single(dir)) = &options.data;
        socket = dir.with_extension("sock");
        options.addrs.push(Addr::Unix(socket.clone()));
        change(options);
    });
    (node, socket)
}

fn run(work: impl Future<Output = ()>) {
    kinetio::Runtime::new().unwrap().block_on(work);
}

#[test]
fn a_cluster_meets_the_engine_contract() {
    let (first, socket) = start(|options| options.cores = 2);
    let nodes = [first, Node::start(|_| {}), Node::start(|_| {}), Node::start(|_| {})];
    run(join(&nodes, 2, 1));
    contract::run(|| Remote::new(socket.clone()));
    // Unfinished uploads leave nothing on any node.
    for node in &nodes {
        assert_eq!(std::fs::read_dir(node.dir.join("tmp")).unwrap().count(), 0);
    }
    drop(nodes);
    assert!(!socket.exists());
}

#[test]
fn a_single_node_meets_the_engine_contract() {
    let (node, socket) = start(|options| {
        let Data::Cluster(dir) = options.data.clone() else { return };
        options.data = Data::Single(dir);
    });
    contract::run(|| Remote::new(socket.clone()));
    let mut remote = Remote::new(socket);
    let id = BlobId([0xab; 16]);
    contract::Engine::put(&mut remote, id, &mut &b"hello"[..]).unwrap();
    let file = node.dir.join(format!("blobs/ab/ab/{}", hex(&id.0)));
    assert_eq!(std::fs::read(file).unwrap(), b"hello");
    run(async {
        let mut client = node.connect().await;
        let shard = "/_gio/v1/shard/000102030405060708090a0b0c0d0e0f";
        assert_eq!(client.send("GET", shard, "", &mut Vec::new()).await, 404);
    });
}

#[test]
fn mistakes_are_refused() {
    let node = Node::start(|_| {});
    let id = path(BlobId([1; 16]));
    run(async {
        let mut client = node.connect().await;
        let mut body = Vec::new();
        // Until it knows the nodes, it cannot know whether there is a blob.
        let mut error = String::new();
        let status = client
            .send_with("GET", &id, "", &mut body, |name, value| {
                if name == "x-gio-error" {
                    value.clone_into(&mut error);
                }
            })
            .await;
        assert_eq!((status, &error[..]), (503, "members-unknown"));
        let wrong = format!("/_gio/v1/cluster/{}", "00".repeat(32));
        assert_eq!(client.put(&wrong, b"{}", &mut body).await, 400);
        join(std::slice::from_ref(&node), 4, 2).await;
        assert_eq!(client.put(&id, b"0123456789", &mut body).await, 200);
        for (method, path, head, want) in [
            ("GET", &id[..], "range: bytes=-3\r\n", 400),
            ("GET", &id, "range: bytes=3-2\r\n", 400),
            ("GET", &id, "range: bytes=0-1,4-5\r\n", 400),
            ("GET", &id, "range: bytes=10-\r\n", 416),
            ("GET", &id, "range: bytes=9-20\r\n", 206),
            ("GET", "/_gio/v1/blob/xyz", "", 400),
            ("POST", &id, "content-length: 0\r\n", 405),
            ("GET", &wrong, "", 405),
        ] {
            body.clear();
            assert_eq!(client.send(method, path, head, &mut body).await, want, "{method} {path} {head}");
        }
    });
}

/// Nodes go away and come back between requests, on connections that are kept.
#[test]
fn restarted_and_lost_nodes() {
    let mut nodes: Vec<_> = (0..4).map(|_| Node::start(|_| {})).collect();
    let content = bytes(5, (3 << 20) + 12_345);
    let ids: Vec<_> = (0..12u8).map(|n| BlobId([n; 16])).collect();
    run(async {
        join(&nodes, 2, 2).await;
        let mut client = nodes[0].connect().await;
        let mut buf = Vec::with_capacity(4 << 20);
        let mut put = async |client: &mut Client, id, content: &[u8]| {
            assert_eq!(client.put(&path(id), content, &mut buf).await, 200);
        };
        for id in &ids[..6] {
            put(&mut client, *id, &content).await;
        }
        // A node still knows the others after a restart.
        nodes[0].restart();
        client = nodes[0].connect().await;
        assert_eq!(client.send("HEAD", &path(ids[0]), "", &mut Vec::new()).await, 200);
        // Everyone else restarts: the connections are dead, and nobody says so.
        for node in &mut nodes[1..] {
            node.restart();
        }
        for id in &ids[6..9] {
            put(&mut client, *id, &content[..1000]).await;
        }
        for node in &nodes[1..] {
            node.connect().await;
        }
        let shards = |id: BlobId| {
            let name = hex(&id.0);
            let count = |node: &Node| {
                let files = std::fs::read_dir(node.dir.join("shards").join(&name[..2])).unwrap();
                files
                    .filter(|file| file.as_ref().unwrap().file_name().to_str().unwrap().starts_with(&name))
                    .count()
            };
            nodes.iter().map(count).sum::<usize>()
        };
        for id in &ids[6..9] {
            assert_eq!(shards(*id), 3, "a dead connection cost a copy");
        }
        // Two of four are gone for good.
        nodes.truncate(2);
        for id in &ids[..6] {
            for (head, status, want) in [
                ("", 200, &content[..]),
                ("range: bytes=1048000-2100000\r\n", 206, &content[1_048_000..2_100_001]),
            ] {
                let mut body = Vec::new();
                assert_eq!(client.send("GET", &path(*id), head, &mut body).await, status);
                assert!(body == want);
            }
        }
        // And three copies cannot be made any more, but two will do.
        put(&mut client, ids[9], b"small").await;
        assert_eq!(client.put(&path(ids[10]), &content, &mut Vec::new()).await, 500);
        assert_eq!(client.send("HEAD", &path(ids[11]), "", &mut Vec::new()).await, 500);
    });
}

/// One more request at a time than there is memory for.
#[test]
fn requests_wait_for_memory() {
    let nodes = [Node::start(|options| options.memory = 1), Node::start(|_| {})];
    let content = bytes(5, 2 << 20);
    run(async {
        join(&nodes, 1, 1).await;
        let md5 = hex(&{
            let mut md5 = Md5::new();
            md5.update(&content);
            md5.finish()
        });
        let mut tasks = Vec::new();
        for n in 0..8u8 {
            let (mut client, content, md5) = (nodes[0].connect().await, content.clone(), md5.clone());
            tasks.push(kinetio::spawn(async move {
                let path = path(BlobId([n; 16]));
                assert_eq!(client.put(&path, &content, &mut Vec::new()).await, 200);
                let (mut body, mut seen) = (Vec::new(), String::new());
                assert_eq!(client.send("GET", &path, "", &mut body).await, 200);
                assert!(body == content);
                let on_header = |name: &str, value: &str| {
                    if name == "x-gio-blob-md5" {
                        value.clone_into(&mut seen);
                    }
                };
                client.send_with("HEAD", &path, "", &mut body, on_header).await;
                assert_eq!(seen, md5);
            }));
        }
        for task in tasks {
            task.await.unwrap();
        }
    });
}

/// A body that ends early is never stored.
#[test]
fn half_a_blob_is_none() {
    let nodes = [Node::start(|_| {}), Node::start(|_| {})];
    run(async {
        join(&nodes, 1, 1).await;
        let id = path(BlobId([3; 16]));
        for sent in [10, 2 << 20] {
            let mut client = nodes[0].connect().await;
            client.head("PUT", &id);
            write!(client.head, "content-length: {}\r\n\r\n", sent + 1).unwrap();
            client.conn.send_head(&mut client.head, Some(sent as u64 + 1)).await.unwrap();
            client.conn.send_body(&mut vec![7; sent]).await.unwrap();
            drop(client);
            kinetio::time::sleep(Duration::from_millis(100)).await;
            assert_eq!(nodes[0].connect().await.send("HEAD", &id, "", &mut Vec::new()).await, 404);
        }
    });
}
