//! One node's shard files on its local disk, in the layout of the Go engine:
//!
//! ```text
//! <root>/shards/<first two digits of the blob>/<blob>.<index>.<total>
//! <root>/tmp/      uploads under way
//! <root>/corrupt/  shards the scrubber found damaged
//! <root>/lock      held by the process that uses the store
//! ```
//!
//! A shard is written to `tmp`, checked against its footer, flushed and renamed
//! into place, so a crash or a cut connection never leaves part of one under
//! its real name.
//!
//! [`Shared::open`] opens the directory once per process. Every core then has
//! its own [`Store`], with its own buffers, so no request waits for a lock or
//! allocates.
//!
//! A node without a cluster has no shards. It keeps every blob whole, as a
//! file of [`Files`].

#![forbid(unsafe_code)]

mod ahead;
mod files;
mod list;
mod metrics;
mod paths;
mod read;
mod scratch;
mod scrub;
mod totals;
mod upload;

use std::cell::{Cell, RefCell};
use std::fs::{self, TryLockError};
use std::io;
use std::path::{Path, PathBuf};
use std::rc::Rc;
use std::sync::Arc;
use std::sync::atomic::AtomicU64;

pub use files::{FileUpload, Files, SharedFiles};
pub use list::Listing;
pub use metrics::Metrics;
pub use read::Shard;
pub use scratch::Scratch;
pub use scrub::{Pass, Scrubber};
pub use upload::Upload;

use paths::Paths;
use totals::Totals;

/// The files of a store that every core shares.
#[derive(Debug)]
pub struct Shared {
    root: PathBuf,
    shards: PathBuf,
    totals: Totals,
    /// Numbers the files in `tmp`.
    uploads: AtomicU64,
    sync: bool,
    metrics: Metrics,
    /// Kept open: the lock goes with it.
    _lock: fs::File,
}

/// How a store works.
#[derive(Clone, Copy, Debug)]
pub struct Options {
    /// Flush every shard before it is reported as stored. Off only for tests:
    /// a power loss could then take shards that were promised.
    pub sync: bool,
}

impl Default for Options {
    fn default() -> Self {
        Self { sync: true }
    }
}

impl Shared {
    /// Opens the store in the directory `root`, which is created if needed.
    /// Removes what uploads a crash cut off have left. This blocks; call it
    /// before the server starts.
    ///
    /// # Errors
    ///
    /// Fails if the directories cannot be made, or if another process uses
    /// them.
    pub fn open(root: &Path, options: Options, metrics: Metrics) -> io::Result<Arc<Self>> {
        let shards = root.join("shards");
        let temporary = root.join("tmp");
        for dir in [&shards, &temporary, &root.join("corrupt")] {
            fs::create_dir_all(dir)?;
        }
        let lock = take(root)?;
        empty(&temporary)?;
        for first in 0..=u8::MAX {
            match fs::create_dir(shards.join(format!("{first:02x}"))) {
                Err(err) if err.kind() != io::ErrorKind::AlreadyExists => return Err(err),
                _ => {}
            }
        }
        if options.sync && cfg!(unix) {
            for dir in [&shards, root] {
                fs::File::open(dir)?.sync_all()?;
            }
        }
        Ok(Arc::new(Self {
            root: root.to_owned(),
            shards,
            totals: Totals::default(),
            uploads: AtomicU64::new(0),
            sync: options.sync,
            metrics,
            _lock: lock,
        }))
    }
}

/// Locks the directory `root` until the file is closed.
fn take(root: &Path) -> io::Result<fs::File> {
    let lock = fs::File::create(root.join("lock"))?;
    lock.try_lock().map_err(|err| match err {
        TryLockError::Error(err) => err,
        TryLockError::WouldBlock => {
            io::Error::new(io::ErrorKind::ResourceBusy, "another process uses this directory")
        }
    })?;
    Ok(lock)
}

/// Removes what uploads that a crash cut off have left.
fn empty(temporary: &Path) -> io::Result<()> {
    for file in fs::read_dir(temporary)? {
        fs::remove_file(file?.path())?;
    }
    Ok(())
}

/// One core's view of the store.
#[derive(Clone, Debug)]
pub struct Store(Rc<Core>);

#[derive(Debug)]
struct Core {
    shared: Arc<Shared>,
    paths: Paths,
    /// The directories under `shards`, opened when first written to and kept
    /// open to flush them.
    dirs: RefCell<Vec<Option<Rc<kinetio::fs::File>>>>,
    /// The total of the shard found last, which the next one likely has too.
    likely: Cell<u16>,
}

impl Store {
    /// A view of `shared` for this core.
    #[must_use]
    pub fn new(shared: Arc<Shared>) -> Self {
        let dirs = RefCell::new((0..=u8::MAX).map(|_| None).collect());
        Self(Rc::new(Core { shared, paths: Paths::default(), dirs, likely: Cell::new(0) }))
    }

    /// The store's counters.
    #[must_use]
    pub fn metrics(&self) -> &Metrics {
        &self.0.shared.metrics
    }
}
