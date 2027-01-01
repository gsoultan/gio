//! A node on a free port, and a client that signs what it sends.
#![allow(dead_code)]

use std::io::Write;
use std::net::SocketAddr;
use std::num::{NonZeroU8, NonZeroU64};
use std::path::PathBuf;
use std::sync::atomic::{AtomicU32, Ordering::Relaxed};
use std::sync::mpsc;
use std::thread::JoinHandle;
use std::time::{Duration, SystemTime, UNIX_EPOCH};

use gio_crypto::{HmacKey, Sha256, crc32c};
use gio_format::{Footer, auth};
use gio_node::{Addr, Data, Options, serve};
use gio_obs::log::{Level, Logger};
use gio_test::data::{bytes, hex};
use kinetio_http::Shutdown;
use kinetio_http::client::ClientConn;

pub const SECRET: &[u8] = b"a secret that only this test uses";
const TIMEOUT: Duration = Duration::from_secs(10);

pub struct Node {
    pub addr: SocketAddr,
    pub dir: PathBuf,
    options: Options,
    shutdown: Shutdown,
    thread: Option<JoinHandle<()>>,
}

impl Node {
    pub fn start(change: impl FnOnce(&mut Options)) -> Self {
        static NEXT: AtomicU32 = AtomicU32::new(0);
        let name = format!("gio-node-{}-{}", std::process::id(), NEXT.fetch_add(1, Relaxed));
        let dir = std::env::temp_dir().join(name);
        let mut options = Options {
            data: Data::Cluster(dir.clone()),
            addrs: vec![Addr::Tcp(([127, 0, 0, 1], 0).into())],
            metrics_addr: None,
            cores: 1,
            memory: 100_000_000,
            scrub_interval: Duration::ZERO,
            scrub_rate: 0,
            heal_rate: 0,
            store: gio_store::Options::default(),
            log: Logger::stderr(Level::Error),
        };
        change(&mut options);
        let mut node =
            Self { addr: ([127, 0, 0, 1], 0).into(), dir, options, shutdown: Shutdown::new(), thread: None };
        node.run();
        node
    }

    fn run(&mut self) {
        let (ready, started) = mpsc::channel();
        let (options, stop) = (self.options.clone(), self.shutdown.clone());
        self.thread = Some(std::thread::spawn(move || {
            let ready = std::sync::Mutex::new(ready);
            let key = HmacKey::new(SECRET);
            serve(options, &key, &stop, |addrs| ready.lock().unwrap().send(addrs.to_vec()).unwrap()).unwrap();
        }));
        let addrs = started.recv_timeout(TIMEOUT).unwrap();
        let tcp = addrs.iter().find_map(|addr| if let Addr::Tcp(addr) = addr { Some(*addr) } else { None });
        self.addr = tcp.unwrap();
    }

    /// Stops it and starts it again at the same address.
    pub fn restart(&mut self) {
        self.shutdown.shutdown();
        self.thread.take().unwrap().join().unwrap();
        self.shutdown = Shutdown::new();
        self.options.addrs = vec![Addr::Tcp(self.addr)];
        self.run();
    }

    pub async fn connect(&self) -> Client {
        let conn = ClientConn::connect("127.0.0.1", self.addr.port(), None, TIMEOUT).await.unwrap();
        Client { conn, key: HmacKey::new(SECRET), head: Vec::with_capacity(1024) }
    }
}

impl Drop for Node {
    fn drop(&mut self) {
        self.shutdown.shutdown();
        let result = self.thread.take().unwrap().join();
        let _ = std::fs::remove_dir_all(&self.dir);
        if !std::thread::panicking() {
            result.unwrap();
        }
    }
}

/// Sends every node the list of all, with a layout.
pub async fn join(nodes: &[Node], data: u8, parity: u8) {
    for (n, node) in nodes.iter().enumerate() {
        let list: Vec<_> = nodes
            .iter()
            .enumerate()
            .map(|(n, node)| format!(r#"{{"id":"n{n}","active":true,"url":"http://{}"}}"#, node.addr))
            .collect();
        let json =
            format!(r#"{{"self":"n{n}","data":{data},"parity":{parity},"nodes":[{}]}}"#, list.join(","));
        let mut sha = Sha256::new();
        sha.update(json.as_bytes());
        let path = format!("/_gio/v1/cluster/{}", hex(&sha.finish()));
        assert_eq!(node.connect().await.put(&path, json.as_bytes(), &mut Vec::new()).await, 204);
    }
}

pub struct Client {
    pub conn: ClientConn,
    pub key: HmacKey,
    pub head: Vec<u8>,
}

impl Client {
    /// Starts a request. The caller ends the head.
    pub fn head(&mut self, method: &str, path: &str) {
        let now = SystemTime::now().duration_since(UNIX_EPOCH).unwrap().as_secs();
        let signed = auth::sign(&self.key, method, path, now);
        self.head.clear();
        write!(self.head, "{method} {path} HTTP/1.1\r\nhost: t\r\nx-gio-auth: {}\r\n", signed.as_str())
            .unwrap();
    }

    /// Uploads `file` in pieces, which go through `piece`.
    pub async fn put(&mut self, path: &str, file: &[u8], piece: &mut Vec<u8>) -> u16 {
        self.head("PUT", path);
        write!(self.head, "content-length: {}\r\n\r\n", file.len()).unwrap();
        self.conn.send_head(&mut self.head, Some(file.len() as u64)).await.unwrap();
        for part in file.chunks(60_000) {
            piece.clear();
            piece.extend_from_slice(part);
            if self.conn.send_body(piece).await.is_err() {
                break;
            }
        }
        let response = self.conn.respond(|_, _| {}).await.unwrap();
        while self.conn.read_body(piece).await.unwrap() > 0 {
            piece.clear();
        }
        response.status.as_u16()
    }

    /// Sends a request without a body and appends the response's to `body`.
    pub async fn send(&mut self, method: &str, path: &str, headers: &str, body: &mut Vec<u8>) -> u16 {
        self.send_with(method, path, headers, body, |_, _| {}).await
    }

    pub async fn send_with(
        &mut self,
        method: &str,
        path: &str,
        headers: &str,
        body: &mut Vec<u8>,
        on_header: impl FnMut(&str, &str),
    ) -> u16 {
        self.head(method, path);
        write!(self.head, "{headers}\r\n").unwrap();
        let response = self.conn.start(&mut self.head, method == "HEAD", on_header).await.unwrap();
        while self.conn.read_body(body).await.unwrap() > 0 {}
        response.status.as_u16()
    }
}

/// The shard file of a blob of `size` bytes that is stored whole.
pub fn shard(size: usize) -> Vec<u8> {
    let block = 1 << 20;
    let footer = Footer {
        data: NonZeroU8::MIN,
        parity: 0,
        index: 0,
        block: NonZeroU64::new(block as u64).unwrap(),
        size: size as u64,
        md5: [5; 16],
    };
    let mut file = Vec::new();
    for part in bytes(3, size).chunks(block) {
        file.extend_from_slice(&crc32c(part).to_be_bytes());
        file.extend_from_slice(part);
    }
    file.extend_from_slice(&footer.encode());
    file
}
