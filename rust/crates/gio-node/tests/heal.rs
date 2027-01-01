//! Healing and changing the layout of blobs, over HTTP between real nodes.
#![allow(clippy::unwrap_used, clippy::panic, clippy::arithmetic_side_effects, clippy::indexing_slicing)]

mod common;

use std::collections::BTreeSet;
use std::io::Write;
use std::path::PathBuf;
use std::time::{Duration, SystemTime, UNIX_EPOCH};

use common::{Client, Node, SECRET, join};
use gio_crypto::HmacKey;
use gio_test::data::{bytes, hex};
use gio_types::BlobId;
use kinetio_http::json::{Number, Value, from_slice};

fn path(id: BlobId) -> String {
    format!("/_gio/v1/blob/{}", hex(&id.0))
}

/// Where a pass may delete everything that is not in use.
fn now() -> String {
    format!("/_gio/v1/heal/{}", SystemTime::now().duration_since(UNIX_EPOCH).unwrap().as_secs() + 10)
}

fn signed(path: &str, ids: &[BlobId]) -> Vec<u8> {
    let mut body: Vec<u8> = ids.iter().flat_map(|id| id.0).collect();
    let mut mac = HmacKey::new(SECRET).start();
    mac.update(path.as_bytes());
    mac.update(b"\n");
    mac.update(&body);
    body.extend_from_slice(&mac.finish());
    body
}

/// Sends a request with a body and returns the lines of the answer.
async fn post(client: &mut Client, path: &str, body: &[u8]) -> (u16, Vec<u8>) {
    client.head("POST", path);
    client.head.extend_from_slice(b"transfer-encoding: chunked\r\n\r\n");
    client.conn.send_head(&mut client.head, None).await.unwrap();
    // In pieces that end anywhere.
    for piece in body.chunks(37) {
        client.conn.send_body(&mut piece.to_vec()).await.unwrap();
    }
    let status = client.conn.respond(|_, _| {}).await.unwrap().status.as_u16();
    let mut answer = Vec::new();
    while client.conn.read_body(&mut answer).await.unwrap() > 0 {}
    (status, answer)
}

fn lines(answer: &[u8]) -> Vec<Value> {
    answer
        .split(|c| *c == b'\n')
        .filter(|line| !line.is_empty())
        .map(|line| {
            from_slice(line).unwrap_or_else(|err| panic!("{err}: {:?}", String::from_utf8_lossy(line)))
        })
        .collect()
}

fn number(line: &Value, name: &str) -> u64 {
    let Some(Value::Number(number)) = line.get(name) else { panic!("{name} in {line:?}") };
    Number::as_u64(*number).unwrap()
}

/// Every shard file there is, with the node that has it.
fn files(nodes: &[Node]) -> BTreeSet<(usize, PathBuf)> {
    let mut found = BTreeSet::new();
    for (number, node) in nodes.iter().enumerate() {
        for dir in std::fs::read_dir(node.dir.join("shards")).unwrap() {
            for file in std::fs::read_dir(dir.unwrap().path()).unwrap() {
                found.insert((number, file.unwrap().path().strip_prefix(&node.dir).unwrap().to_owned()));
            }
        }
    }
    found
}

fn run(work: impl Future<Output = ()>) {
    kinetio::Runtime::new().unwrap().block_on(work);
}

const COUNTS: [&str; 5] = ["copied", "rebuilt", "removed", "failed", "missing"];

#[test]
fn a_pass_repairs_and_collects() {
    let nodes: Vec<_> = (0..4).map(|_| Node::start(|_| {})).collect();
    let large = bytes(5, (5 << 20) + 4321);
    let ids: Vec<_> = (0..24u8).map(|n| BlobId([n.wrapping_mul(37); 16])).collect();
    let content = |n: usize| &large[..[0, 1000, large.len()][n % 3]];
    run(async {
        join(&nodes, 2, 1).await;
        let mut client = nodes[0].connect().await;
        for (n, id) in ids.iter().enumerate() {
            assert_eq!(client.put(&path(*id), content(n), &mut Vec::new()).await, 200);
        }
        let (used, unused) = ids.split_at(20);
        let good: BTreeSet<_> = files(&nodes)
            .into_iter()
            .filter(|(_, path)| {
                let name = path.file_name().unwrap().to_str().unwrap();
                !unused.iter().any(|id| name.starts_with(&hex(&id.0)))
            })
            .collect();
        assert_eq!(good.len(), 60);

        // One shard of each is lost, misplaced, or there twice.
        let mut expected = [0; 3];
        for (n, id) in used.iter().enumerate() {
            let name = hex(&id.0);
            let (holder, path) =
                good.iter().find(|(_, path)| path.to_str().unwrap().contains(&name)).cloned().unwrap();
            let from = nodes[holder].dir.join(&path);
            let free = (0..4).find(|n| {
                !good.contains(&(*n, path.clone()))
                    && !good
                        .iter()
                        .any(|(holder, path)| holder == n && path.to_str().unwrap().contains(&name))
            });
            let to = nodes[free.unwrap()].dir.join(&path);
            match n % 4 {
                0 => {
                    std::fs::remove_file(from).unwrap();
                    expected[1] += 1;
                }
                1 => {
                    std::fs::rename(from, to).unwrap();
                    (expected[0], expected[2]) = (expected[0] + 1, expected[2] + 1);
                }
                2 => {
                    std::fs::copy(from, to).unwrap();
                    expected[2] += 1;
                }
                _ => {}
            }
        }
        // One is gone.
        let gone = BlobId([0xee; 16]);
        let all: Vec<_> = used.iter().copied().chain([gone]).collect();
        let path = now();
        let (status, answer) = post(&mut client, &path, &signed(&path, &all)).await;
        assert_eq!(status, 200);
        let lines = lines(&answer);
        let lost: Vec<_> =
            lines.iter().filter_map(|line| line.get("lost").and(line.get("blob"))?.as_str()).collect();
        assert_eq!(lost, [hex(&gone.0)]);
        let last = lines.last().unwrap();
        assert!(matches!(last.get("done"), Some(Value::Bool(true))));
        let [copied, rebuilt, removed] = expected;
        // A small blob is the same on every node, so a lost shard of it is not
        // computed but copied.
        assert_eq!(COUNTS.map(|name| number(last, name)).iter().sum::<u64>(), copied + rebuilt + removed + 1);
        assert_eq!(number(last, "removed"), removed);
        assert_eq!((number(last, "blobs"), number(last, "collected"), number(last, "waiting")), (21, 4, 0));
        let Some(Value::Array(members)) = last.get("nodes") else { panic!() };
        assert_eq!(members.len(), 4);
        assert_eq!(members[3].get("id").unwrap().as_str(), Some("n3"));
        assert!(files(&nodes) == good);
        for (n, id) in used.iter().enumerate() {
            let mut body = Vec::new();
            assert_eq!(client.send("GET", &self::path(*id), "", &mut body).await, 200);
            assert!(body == content(n));
        }
    });
}

#[test]
fn a_node_that_is_lost_and_one_that_is_new() {
    let mut nodes: Vec<_> = (0..4).map(|_| Node::start(|_| {})).collect();
    let content = bytes(5, (3 << 20) + 4321);
    let ids: Vec<_> = (0..12u8).map(|n| BlobId([n.wrapping_mul(37); 16])).collect();
    run(async {
        join(&nodes[..3], 2, 1).await;
        let mut client = nodes[0].connect().await;
        for id in &ids {
            assert_eq!(client.put(&path(*id), &content, &mut Vec::new()).await, 200);
        }
        join(&nodes, 2, 1).await;
        let path = now();
        let (_, answer) = post(&mut client, &path, &signed(&path, &ids)).await;
        let last = lines(&answer).pop().unwrap();
        let moved = number(&last, "copied");
        assert!(moved > 0);
        assert_eq!(COUNTS.map(|name| number(&last, name)), [moved, 0, moved, 0, 0]);
        // The last does not answer; nothing is done about it.
        let held = files(&nodes).iter().filter(|(node, _)| *node == 3).count() as u64;
        nodes.pop();
        let before = files(&nodes);
        let path = now();
        let (_, answer) = post(&mut client, &path, &signed(&path, &ids)).await;
        let last = lines(&answer).pop().unwrap();
        assert_eq!(COUNTS.map(|name| number(&last, name)), [0; 5]);
        assert!(files(&nodes) == before);
        // Until it is not a part of the cluster any more.
        join(&nodes, 2, 1).await;
        let path = now();
        let (_, answer) = post(&mut client, &path, &signed(&path, &ids)).await;
        let last = lines(&answer).pop().unwrap();
        assert!(held > 0 && number(&last, "rebuilt") == held);
        assert_eq!(files(&nodes).len(), 36);
    });
}

/// Without this, half a list would delete the other half.
#[test]
fn only_a_whole_signed_list_counts() {
    let node = Node::start(|_| {});
    let ids = [BlobId([1; 16]), BlobId([2; 16]), BlobId([3; 16])];
    run(async {
        let mut client = node.connect().await;
        let heal = now();
        let good = signed(&heal, &ids);
        assert_eq!(post(&mut client, &heal, &good).await.0, 503);
        join(std::slice::from_ref(&node), 2, 1).await;
        for id in &ids {
            assert_eq!(client.put(&path(*id), b"content", &mut Vec::new()).await, 200);
        }
        let other = now().replace("heal/1", "heal/2");
        let mut flipped = good.clone();
        flipped[20] ^= 1;
        for (path, body) in [
            (&heal, &good[..good.len() - 16]),
            (&heal, &good[16..]),
            (&heal, &good[..good.len() - 1]),
            (&heal, &flipped),
            (&heal, b""),
            (&heal, &good[..48]),
            (&heal, &[&good[..], b"x"].concat()),
            (&other, &good),
        ] {
            assert_eq!(post(&mut client, path, body).await.0, 403);
        }
        assert_eq!(client.send("GET", &heal, "", &mut Vec::new()).await, 405);
        // One that is cut off.
        let mut cut = node.connect().await;
        cut.head("POST", &heal);
        write!(cut.head, "content-length: {}\r\n\r\n", good.len()).unwrap();
        cut.conn.send_head(&mut cut.head, Some(good.len() as u64)).await.unwrap();
        cut.conn.send_body(&mut good[..40].to_vec()).await.unwrap();
        drop(cut);
        kinetio::time::sleep(Duration::from_millis(100)).await;
        assert_eq!(files(std::slice::from_ref(&node)).len(), 3);

        // None is in use.
        let (status, answer) = post(&mut client, &heal, &signed(&heal, &[])).await;
        assert_eq!((status, number(lines(&answer).last().unwrap(), "collected")), (200, 3));
        assert!(files(std::slice::from_ref(&node)).is_empty());
        assert_eq!(std::fs::read_dir(node.dir.join("tmp")).unwrap().count(), 0);
    });
}

/// Whoever asked for a pass can end it.
#[test]
fn a_pass_that_nobody_waits_for_ends() {
    let nodes = [Node::start(|options| options.heal_rate = 1 << 20), Node::start(|_| {})];
    let content = bytes(5, 1 << 20);
    let ids: Vec<_> = (0..8u8).map(|n| BlobId([n; 16])).collect();
    run(async {
        join(&nodes, 1, 1).await;
        let mut client = nodes[0].connect().await;
        for id in &ids {
            assert_eq!(client.put(&path(*id), &content, &mut Vec::new()).await, 200);
        }
        for (node, file) in files(&nodes).iter().filter(|(node, _)| *node == 1) {
            std::fs::remove_file(nodes[*node].dir.join(file)).unwrap();
        }
        // At 1 MiB per second, with a request all the time.
        let busy = kinetio::spawn(async move {
            loop {
                client.send("HEAD", &path(BlobId([0; 16])), "", &mut Vec::new()).await;
                kinetio::time::sleep(Duration::from_millis(20)).await;
            }
        });
        let mut client = nodes[0].connect().await;
        let heal = now();
        let body = signed(&heal, &ids);
        client.head("POST", &heal);
        write!(client.head, "content-length: {}\r\n\r\n", body.len()).unwrap();
        client.conn.send_head(&mut client.head, Some(body.len() as u64)).await.unwrap();
        client.conn.send_body(&mut body.clone()).await.unwrap();
        assert_eq!(client.conn.respond(|_, _| {}).await.unwrap().status.as_u16(), 200);
        let mut answer = Vec::new();
        client.conn.read_body(&mut answer).await.unwrap();
        let first = lines(&answer).pop().unwrap();
        assert!(number(&first, "waiting") > 2 && matches!(first.get("done"), Some(Value::Bool(false))));
        drop(client);
        kinetio::time::sleep(Duration::from_secs(3)).await;
        let count = files(&nodes).len();
        kinetio::time::sleep(Duration::from_secs(3)).await;
        assert!(count < 16 && files(&nodes).len() == count);
        drop(busy);
    });
}

#[test]
fn a_new_layout() {
    let nodes: Vec<_> = (0..3).map(|_| Node::start(|_| {})).collect();
    let content = bytes(5, (3 << 20) + 4321);
    let ids = [BlobId([1; 16]), BlobId([2; 16])];
    run(async {
        join(&nodes, 2, 1).await;
        let mut client = nodes[0].connect().await;
        assert_eq!(client.put(&path(ids[0]), &content, &mut Vec::new()).await, 200);
        let relayout = |id: BlobId| format!("/_gio/v1/relayout/{}", hex(&id.0));
        assert_eq!(post(&mut client, &relayout(ids[0]), b"").await, (200, b"{}\n".to_vec()));
        join(&nodes, 1, 1).await;
        let (status, answer) = post(&mut client, &relayout(ids[0]), b"").await;
        assert_eq!(status, 200);
        let line = lines(&answer).pop().unwrap();
        let new: BlobId = line.get("blob").unwrap().as_str().unwrap().parse().unwrap();
        assert_eq!(files(&nodes).len(), 5);
        assert_eq!(client.send("DELETE", &path(ids[0]), "", &mut Vec::new()).await, 204);
        let mut body = Vec::new();
        assert_eq!(client.send("GET", &path(new), "", &mut body).await, 200);
        assert!(body == content);
        assert_eq!(post(&mut client, &relayout(new), b"").await, (200, b"{}\n".to_vec()));
        let (status, answer) = post(&mut client, &relayout(ids[1]), b"").await;
        assert_eq!((status, &answer[..]), (200, &b"{\"error\":\"blob not found\"}\n"[..]));
        assert_eq!(client.send("GET", &relayout(new), "", &mut Vec::new()).await, 405);
    });
}
