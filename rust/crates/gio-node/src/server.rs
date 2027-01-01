use std::cell::RefCell;
use std::fmt;
use std::io;
use std::net::SocketAddr;
use std::path::{Path, PathBuf};
use std::rc::Rc;
use std::str::FromStr;
use std::sync::Arc;
use std::time::{Duration, Instant};

use gio_cluster::Pace;
use gio_crypto::HmacKey;
use gio_erasure::Hasher;
use gio_obs::log::Logger;
use gio_obs::metrics::Registry;
use gio_store::{Files, Shared, SharedFiles, Store};
use kinetio::net::TcpListener;
use kinetio_http::{Balance, Config, CoreServer, Request, Response, Shutdown, serve_on, service_fn};

use crate::members::{Coded, Current};
use crate::metrics::Metrics;
use crate::nodes::Nodes;
use crate::service::{Core, Kept, Node, STALLED, log_corrupt};

/// What the node keeps, and in which directory.
#[derive(Clone, Debug)]
pub enum Data {
    /// The shards of a cluster's node, and with the other nodes the cluster's
    /// blobs: the directory `cluster` in the Go node's data directory.
    Cluster(PathBuf),
    /// The blobs of a single node: the directory `engine` there.
    Single(PathBuf),
}

/// Where the node listens.
#[derive(Clone, Debug, PartialEq, Eq)]
pub enum Addr {
    /// `host:port`
    Tcp(SocketAddr),
    /// `unix:/path/to/socket`
    Unix(PathBuf),
}

impl FromStr for Addr {
    type Err = &'static str;

    fn from_str(text: &str) -> Result<Self, Self::Err> {
        match text.strip_prefix("unix:") {
            Some("") => Err("the path of the socket is missing"),
            Some(_) if cfg!(not(unix)) => Err("this system has no Unix sockets"),
            Some(path) => Ok(Self::Unix(path.into())),
            None => text.parse().map(Self::Tcp).map_err(|_| "neither address:port nor unix:/path"),
        }
    }
}

impl fmt::Display for Addr {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        match self {
            Self::Tcp(addr) => addr.fmt(f),
            Self::Unix(path) => write!(f, "unix:{}", path.display()),
        }
    }
}

/// How the node runs.
#[derive(Clone, Debug)]
pub struct Options {
    /// What it keeps.
    pub data: Data,
    /// The addresses of the internal API.
    pub addrs: Vec<Addr>,
    /// The address of the metrics page.
    pub metrics_addr: Option<SocketAddr>,
    /// How many cores to use; zero is all.
    pub cores: usize,
    /// How many bytes of memory blobs may take that are being stored or read. A
    /// request that would need more waits.
    pub memory: u64,
    /// How often every shard is read and checked; zero is never.
    pub scrub_interval: Duration,
    /// How many bytes per second that may read; zero is without limit.
    pub scrub_rate: u64,
    /// How many bytes per second repairing blobs may move while there are
    /// requests; zero is without limit.
    pub heal_rate: u64,
    /// How the disk is used.
    pub store: gio_store::Options,
    /// Where log lines go.
    pub log: Logger,
}

/// The files that every core shares.
#[derive(Clone)]
enum Opened {
    Cluster(Arc<Shared>, Arc<Current>),
    Single(Arc<SharedFiles>),
}

/// A bound address, for every core to listen on.
#[derive(Clone)]
enum Bound {
    Tcp(SocketAddr),
    #[cfg(unix)]
    Unix(Arc<Socket>),
}

/// How often a core gives back memory and connections that it does not need.
const TRIM: Duration = Duration::from_secs(10);

/// Serves until `shutdown`. `ready` gets the addresses once requests are
/// answered.
///
/// # Errors
///
/// Fails if the store or an address cannot be opened.
pub fn serve(
    options: Options,
    key: &HmacKey,
    shutdown: &Shutdown,
    ready: impl Fn(&[Addr]) + Sync,
) -> io::Result<()> {
    let mut registry = Registry::new();
    let store_metrics = gio_store::Metrics::register(&mut registry);
    let metrics = Arc::new(Metrics::register(&mut registry));
    let registry = Arc::new(registry);
    let pace = Arc::new(Pace::new(options.heal_rate));
    let named = |dir: &Path, err: io::Error| io::Error::new(err.kind(), format!("{}: {err}", dir.display()));
    let opened = match &options.data {
        Data::Cluster(dir) => {
            let shared = Shared::open(dir, options.store, store_metrics).map_err(|err| named(dir, err))?;
            Opened::Cluster(shared, Arc::new(Current::open(dir)))
        }
        Data::Single(dir) => {
            Opened::Single(SharedFiles::open(dir, options.store).map_err(|err| named(dir, err))?)
        }
    };
    let mut bound = Vec::new();
    for addr in &options.addrs {
        bound.push(match addr {
            Addr::Tcp(addr) => Bound::Tcp(free(*addr)?),
            #[cfg(unix)]
            Addr::Unix(path) => Bound::Unix(Arc::new(Socket::bind(path).map_err(|err| named(path, err))?)),
            #[cfg(not(unix))]
            Addr::Unix(_) => return Err(io::ErrorKind::Unsupported.into()),
        });
    }
    let addrs: Vec<Addr> = bound.iter().map(Bound::addr).collect();
    let metrics_addr = options.metrics_addr.map(free).transpose()?;

    let cores = match options.cores {
        0 => std::thread::available_parallelism().map_or(1, usize::from),
        cores => cores,
    };
    let coding = coding(options.memory, cores);
    let balance = Balance::new(cores);
    let (options, ready, bound, addrs, balance) = (&options, &ready, &bound, &addrs, &balance);
    let cores = kinetio::Builder::new().workers(cores).run(move |core| {
        let (opened, metrics, registry) = (opened.clone(), metrics.clone(), registry.clone());
        let pace = pace.clone();
        async move {
            let mut listening = Vec::new();
            for bound in bound {
                listening.push(bound.listen()?);
            }
            let key = Rc::new(key.clone());
            let kept = match opened {
                Opened::Single(shared) => Kept::Files(Files::new(shared)),
                Opened::Cluster(shared, current) => {
                    let store = Store::new(shared);
                    if core == 0 {
                        kinetio::spawn(maintain(store.clone(), options.clone()));
                    }
                    let nodes = Nodes { store: store.clone(), key: key.clone() };
                    Kept::Shards(store, Coded::new(nodes, coding, current))
                }
            };
            let node = Node(Rc::new(Core {
                kept,
                key,
                metrics,
                pace,
                log: options.log,
                hasher: Hasher::default(),
                buffers: RefCell::default(),
            }));
            if core == 0 {
                if let Some(addr) = metrics_addr {
                    kinetio::spawn(serve_metrics(TcpListener::bind(addr)?, registry, shutdown.clone()));
                }
                ready(addrs);
            }
            kinetio::spawn(trim(node.clone()));
            let mut config = Config::default();
            // Longer than the Go node keeps an idle connection, so that it
            // never sends a shard down one that is being closed.
            config.keep_alive_timeout = Duration::from_secs(150);
            // The healer may take its time to read a listing, when the other
            // nodes have many more shards than this one.
            config.request_timeout = STALLED;
            // The Go node keeps its connections, and those of a few large
            // blobs could all be on one core.
            let server = CoreServer::new(node, config).with_shutdown(shutdown.clone()).balance(balance, core);
            listening.into_iter().fold(server, |server, listener| listener.add_to(server)).serve().await
        }
    })?;
    cores.into_iter().collect()
}

/// Has every core use its part of `memory`: half of it for blobs being stored,
/// which take a block with its parity each, and half for those being read, of
/// which a block is there at a time.
fn coding(memory: u64, cores: usize) -> gio_erasure::Options {
    let options = gio_erasure::Options::default();
    let block = options.block as u64;
    let half = memory.checked_div((cores as u64).saturating_mul(2)).unwrap_or(memory);
    let count = |size: u64| half.checked_div(size).and_then(|n| usize::try_from(n).ok()).unwrap_or(1).max(1);
    // Parity is at most as much again.
    gio_erasure::Options { writes: count(block.saturating_mul(2)), reads: count(block), ..options }
}

async fn trim(node: Node) {
    loop {
        kinetio::time::sleep(TRIM).await;
        if let Kept::Shards(_, coded) = &node.0.kept {
            coded.trim();
        }
    }
}

/// An open listener of one core.
enum Listening {
    Tcp(TcpListener),
    #[cfg(unix)]
    Unix(kinetio::net::UnixListener),
}

impl Listening {
    fn add_to(self, server: CoreServer<Node>) -> CoreServer<Node> {
        match self {
            Self::Tcp(listener) => server.listen(listener),
            #[cfg(unix)]
            Self::Unix(listener) => server.listen_unix(listener),
        }
    }
}

impl Bound {
    fn addr(&self) -> Addr {
        match self {
            Self::Tcp(addr) => Addr::Tcp(*addr),
            #[cfg(unix)]
            Self::Unix(socket) => Addr::Unix(socket.path.clone()),
        }
    }

    fn listen(&self) -> io::Result<Listening> {
        Ok(match self {
            Self::Tcp(addr) => Listening::Tcp(TcpListener::bind_reuseport(addr)?),
            #[cfg(unix)]
            Self::Unix(socket) => Listening::Unix(socket.listener.try_clone()?.into()),
        })
    }
}

/// A Unix socket, whose file is removed in the end.
#[cfg(unix)]
struct Socket {
    listener: std::os::unix::net::UnixListener,
    path: PathBuf,
}

#[cfg(unix)]
impl Socket {
    fn bind(path: &Path) -> io::Result<Self> {
        use std::os::unix::fs::FileTypeExt;
        use std::os::unix::net::{UnixListener, UnixStream};
        // One that a crash left would be in the way. It is removed only if
        // nothing answers on it.
        let left = std::fs::symlink_metadata(path).is_ok_and(|file| file.file_type().is_socket());
        if left {
            if UnixStream::connect(path).is_ok() {
                return Err(io::ErrorKind::AddrInUse.into());
            }
            std::fs::remove_file(path)?;
        }
        Ok(Self { listener: UnixListener::bind(path)?, path: path.to_owned() })
    }
}

#[cfg(unix)]
impl Drop for Socket {
    fn drop(&mut self) {
        let _ = std::fs::remove_file(&self.path);
    }
}

/// How long an address may stay taken. The system closes the sockets of a
/// killed process a little after it is gone, once their io_uring is taken down,
/// and by then it may have been restarted.
const TAKEN: Duration = Duration::from_secs(3);

/// Fails if something listens on `addr`: every core listens on the same
/// address, and the system would let another process join them. Picks the port
/// if that is zero.
fn free(addr: SocketAddr) -> io::Result<SocketAddr> {
    let started = Instant::now();
    loop {
        match std::net::TcpListener::bind(addr).and_then(|listener| listener.local_addr()) {
            Err(err) if err.kind() == io::ErrorKind::AddrInUse && started.elapsed() < TAKEN => {
                std::thread::sleep(Duration::from_millis(20));
            }
            result => return result.map_err(|err| io::Error::new(err.kind(), format!("{addr}: {err}"))),
        }
    }
}

/// What the store needs besides requests.
async fn maintain(store: Store, options: Options) {
    let log = options.log;
    match store.learn().await {
        Ok(shards) => drop(log.info("shard store ready").field("shards", shards)),
        // Requests list directories instead, which works and takes longer.
        Err(err) => drop(log.error("reading the shard directories").field("err", err)),
    }
    if options.scrub_interval.is_zero() {
        return;
    }
    let mut scrubber = store.scrubber(options.scrub_rate);
    loop {
        kinetio::time::sleep(options.scrub_interval).await;
        match scrubber.pass(|name| log_corrupt(log, name)).await {
            Ok(pass) => {
                let line = if pass.corrupt > 0 || pass.unreadable > 0 {
                    log.warn("scrub found damage")
                } else {
                    log.info("scrub found no damage")
                };
                let line = line.field("checked", pass.checked).field("corrupt", pass.corrupt);
                drop(line.field("unreadable", pass.unreadable));
            }
            Err(err) => drop(log.error("scrub").field("err", err)),
        }
    }
}

async fn serve_metrics(listener: TcpListener, registry: Arc<Registry>, shutdown: Shutdown) {
    let page = service_fn(async move |req: Request<'_>| {
        if req.path() != "/metrics" {
            return Response::new(kinetio_http::StatusCode::NOT_FOUND);
        }
        let mut page = String::new();
        registry.write(&mut page);
        Response::text(page)
    });
    // Accepting connections does not fail for good.
    let _ = serve_on(listener, page, Config::default(), Some(shutdown)).await;
}
