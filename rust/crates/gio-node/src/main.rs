//! `gio-node`: keeps the shards of one gio node. Start it next to
//! `gio server --shard-store`.

#![forbid(unsafe_code)]

use std::error::Error;
use std::path::{Path, PathBuf};
use std::process::ExitCode;
use std::time::Duration;

use gio_node::{Options, from_cluster_file, from_file, serve};
use gio_obs::flags::{FlagError, Flags};
use gio_obs::log::{Level, Logger};
use kinetio_http::Shutdown;

fn main() -> ExitCode {
    match run() {
        Ok(()) => ExitCode::SUCCESS,
        Err(err) => match err.downcast_ref::<FlagError>() {
            Some(FlagError::Help(text)) => {
                print!("{text}");
                ExitCode::SUCCESS
            }
            _ => {
                eprintln!("gio-node: {err}");
                ExitCode::FAILURE
            }
        },
    }
}

fn run() -> Result<(), Box<dyn Error>> {
    let mut flags = Flags::new("gio-node");
    flags.value("data", "", "directory of the shards: DIR/cluster for a Go node with --data DIR");
    flags.value(
        "addr",
        "127.0.0.1:9600",
        "address to listen on; only this machine's Go node needs to reach it",
    );
    flags.value("cluster", "", "cluster file with the secret that requests are signed with");
    flags.value("secret-file", "", "file with that secret, instead of --cluster");
    flags.value("cores", "0", "processor cores to use; 0 is all");
    flags.value("scrub-interval", "24h", "how often every shard is read and checked; 0 is never");
    flags.value("scrub-rate", "128", "megabytes per second that checking may read; 0 is without limit");
    flags.value("metrics-addr", "", "address of the Prometheus page /metrics; none if empty");
    flags.switch("no-sync", "do not flush shards to the disk; a power loss then loses data");
    flags.switch("v", "log every request");
    let flags = flags.parse(std::env::args().skip(1))?;

    if flags.text("data").is_empty() {
        return Err("--data is required; --help lists the flags".into());
    }
    let (file, read): (&str, fn(&Path) -> _) = match (flags.text("cluster"), flags.text("secret-file")) {
        ("", "") => return Err("--cluster or --secret-file is required; --help lists the flags".into()),
        ("", file) => (file, from_file),
        (file, "") => (file, from_cluster_file),
        _ => return Err("give --cluster or --secret-file, not both".into()),
    };
    let key = read(Path::new(file)).map_err(|err| format!("{file}: {err}"))?;
    let log = Logger::stderr(if flags.is_on("v") { Level::Debug } else { Level::Info });
    let sync = !flags.is_on("no-sync");
    let options = Options {
        data: PathBuf::from(flags.text("data")),
        addr: flags.get("addr")?,
        metrics_addr: match flags.text("metrics-addr") {
            "" => None,
            _ => Some(flags.get("metrics-addr")?),
        },
        cores: flags.get("cores")?,
        scrub_interval: flags.duration("scrub-interval")?,
        scrub_rate: flags.get::<u64>("scrub-rate")?.saturating_mul(1_000_000),
        store: gio_store::Options { sync },
        log,
    };
    let shutdown = Shutdown::new();
    stop_on_signals(&shutdown)?;
    serve(options, &key, &shutdown, |addr| drop(log.info("listening").field("addr", addr)))?;
    log.info("stopped");
    Ok(())
}

/// Lets requests under way finish on Ctrl-C or a request to stop. Being killed
/// is safe too.
#[cfg(unix)]
fn stop_on_signals(shutdown: &Shutdown) -> std::io::Result<()> {
    use kinetio::signal::{Signal, Signals, block};
    const STOP: [Signal; 2] = [Signal::Interrupt, Signal::Terminate];
    // Before any other thread starts, so that all inherit it.
    block(&STOP)?;
    let shutdown = shutdown.clone();
    std::thread::Builder::new().name("signals".into()).spawn(move || {
        let wait = kinetio::Runtime::new().and_then(|runtime| {
            runtime.try_block_on(async { Signals::new(&STOP)?.recv().await.map(|_| ()) })?
        });
        if wait.is_ok() {
            shutdown.shutdown();
            // A request that never ends must not keep the process.
            std::thread::sleep(Duration::from_secs(10));
            std::process::exit(0);
        }
    })?;
    Ok(())
}

#[cfg(not(unix))]
fn stop_on_signals(_: &Shutdown) -> std::io::Result<()> {
    Ok(())
}
