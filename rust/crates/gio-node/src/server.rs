use std::cell::RefCell;
use std::io;
use std::net::SocketAddr;
use std::path::PathBuf;
use std::rc::Rc;
use std::sync::Arc;
use std::time::{Duration, Instant};

use gio_crypto::HmacKey;
use gio_obs::log::Logger;
use gio_obs::metrics::Registry;
use gio_store::{Shared, Store};
use kinetio::net::TcpListener;
use kinetio_http::{Config, Request, Response, Shutdown, serve_on, service_fn};

use crate::metrics::Metrics;
use crate::service::{Shards, log_corrupt};

/// How the node runs.
#[derive(Clone, Debug)]
pub struct Options {
    /// Where the shards are: the directory `cluster` in the Go node's data
    /// directory.
    pub data: PathBuf,
    /// The address of the internal API.
    pub addr: SocketAddr,
    /// The address of the metrics page.
    pub metrics_addr: Option<SocketAddr>,
    /// How many cores to use; zero is all.
    pub cores: usize,
    /// How often every shard is read and checked; zero is never.
    pub scrub_interval: Duration,
    /// How many bytes per second that may read; zero is without limit.
    pub scrub_rate: u64,
    /// How the disk is used.
    pub store: gio_store::Options,
    /// Where log lines go.
    pub log: Logger,
}

/// Serves until `shutdown`. `ready` gets the address once requests are
/// answered.
///
/// # Errors
///
/// Fails if the store or an address cannot be opened.
pub fn serve(
    options: Options,
    key: &HmacKey,
    shutdown: &Shutdown,
    ready: impl Fn(SocketAddr) + Sync,
) -> io::Result<()> {
    let mut registry = Registry::new();
    let store_metrics = gio_store::Metrics::register(&mut registry);
    let metrics = Arc::new(Metrics::register(&mut registry));
    let registry = Arc::new(registry);
    let shared = Shared::open(&options.data, options.store, store_metrics)
        .map_err(|err| io::Error::new(err.kind(), format!("{}: {err}", options.data.display())))?;
    let addr = free(options.addr)?;
    let metrics_addr = options.metrics_addr.map(free).transpose()?;

    let mut builder = kinetio::Builder::new();
    if options.cores > 0 {
        builder = builder.workers(options.cores);
    }
    let (options, ready) = (&options, &ready);
    let cores = builder.run(move |core| {
        let (shared, metrics, registry) = (shared.clone(), metrics.clone(), registry.clone());
        async move {
            let store = Store::new(shared);
            let listener = TcpListener::bind_reuseport(addr)?;
            if core == 0 {
                if let Some(addr) = metrics_addr {
                    kinetio::spawn(serve_metrics(TcpListener::bind(addr)?, registry, shutdown.clone()));
                }
                kinetio::spawn(maintain(store.clone(), options.clone()));
                ready(addr);
            }
            let service = Shards {
                store,
                key: Rc::new(key.clone()),
                metrics,
                log: options.log,
                buffers: RefCell::default(),
            };
            let mut config = Config::default();
            // Longer than the Go node keeps an idle connection, so that it
            // never sends a shard down one that is being closed.
            config.keep_alive_timeout = Duration::from_secs(150);
            serve_on(listener, service, config, Some(shutdown.clone())).await
        }
    })?;
    cores.into_iter().collect()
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
