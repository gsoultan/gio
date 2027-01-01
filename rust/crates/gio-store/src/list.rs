use std::io::{self, ErrorKind};
use std::path::PathBuf;
use std::sync::Arc;
use std::time::{Duration, UNIX_EPOCH};

use gio_format::{Entry, ShardName};
use gio_types::Error;
use kinetio::fs::{self, ReadDir};

use crate::{Shared, Store};

/// Shards looked at in one turn on the blocking pool.
const BATCH: usize = 512;

/// All shard files, directory by directory.
pub(crate) struct Walk {
    store: Store,
    next: u16,
    dir: Option<(u8, ReadDir)>,
}

impl Walk {
    pub(crate) fn new(store: Store) -> Self {
        Self { store, next: 0, dir: None }
    }

    pub(crate) async fn next(&mut self) -> io::Result<Option<ShardName>> {
        loop {
            if let Some(name) = self.next_here().await? {
                return Ok(Some(name));
            }
            if !self.enter().await? {
                return Ok(None);
            }
        }
    }

    /// Goes to the next directory. Returns false after the last.
    async fn enter(&mut self) -> io::Result<bool> {
        let Ok(first) = u8::try_from(self.next) else { return Ok(false) };
        self.next = self.next.saturating_add(1);
        self.dir = Some((first, fs::read_dir(self.store.0.dir(first)).await?));
        Ok(true)
    }

    /// The next file of the directory it is in.
    async fn next_here(&mut self) -> io::Result<Option<ShardName>> {
        let Some((first, dir)) = &mut self.dir else { return Ok(None) };
        while let Some(entry) = dir.next_entry().await? {
            // A shard in the wrong directory is one that no request finds.
            let name = ShardName::parse(entry.file_name().as_encoded_bytes());
            if let Some(name) = name.filter(|name| name.blob.0.first() == Some(first)) {
                self.store.0.shared.totals.add(name.total);
                return Ok(Some(name));
            }
        }
        self.dir = None;
        Ok(None)
    }
}

/// The listing of every shard on this node, one line each: see
/// [`Entry::line`]. They are in the order of their names, so that the healer can
/// go through those of all nodes side by side, without having to keep any.
pub struct Listing {
    walk: Walk,
    /// Away while the blocking pool has it.
    batch: Option<Batch>,
}

struct Batch {
    shared: Arc<Shared>,
    /// What is in one directory, and how many of those were listed.
    names: Vec<ShardName>,
    done: usize,
    path: PathBuf,
}

impl Listing {
    /// Appends more lines to `out`. Returns false after the last.
    ///
    /// # Errors
    ///
    /// Fails if a directory cannot be read. What was listed is not all of it
    /// then, and must not pass for it: the healer takes a shard that is not
    /// listed for lost.
    pub async fn next(&mut self, out: &mut Vec<u8>) -> Result<bool, Error> {
        let mut batch = self.batch.take().ok_or(Error::Io(ErrorKind::Other))?;
        let mut sorted = true;
        while batch.done >= batch.names.len() {
            (batch.done, sorted) = (0, false);
            batch.names.clear();
            if !self.walk.enter().await? {
                self.batch = Some(batch);
                return Ok(false);
            }
            while let Some(name) = self.walk.next_here().await? {
                batch.names.push(name);
            }
        }
        // The times and lengths come from the files' inodes, which may have to
        // be read from the disk one by one.
        let mut lines = std::mem::take(out);
        (batch, *out) = kinetio::spawn_blocking(move || {
            if !sorted {
                batch.names.sort_unstable();
            }
            batch.stat(&mut lines);
            (batch, lines)
        })
        .await;
        self.batch = Some(batch);
        Ok(true)
    }
}

impl Batch {
    fn stat(&mut self, out: &mut Vec<u8>) {
        let from = self.done.min(self.names.len());
        self.done = from.saturating_add(BATCH);
        for name in self.names.iter().skip(from).take(BATCH) {
            self.shared.locate(name, &mut self.path);
            let meta = match std::fs::metadata(&self.path) {
                Ok(meta) => meta,
                // Deleted meanwhile.
                Err(err) if err.kind() == ErrorKind::NotFound => continue,
                // Left out, so that the healer makes a new one.
                Err(_) => {
                    self.shared.metrics.unreadable.add(1);
                    continue;
                }
            };
            let modified = meta.modified().ok().and_then(|time| time.duration_since(UNIX_EPOCH).ok());
            let modified = modified.unwrap_or(Duration::ZERO).as_secs();
            out.extend_from_slice(Entry { name: *name, size: meta.len(), modified }.line().as_bytes());
        }
    }
}

impl Store {
    /// Starts to list every shard.
    #[must_use]
    pub fn listing(&self) -> Listing {
        let shared = self.0.shared.clone();
        let batch = Batch { shared, names: Vec::new(), done: 0, path: PathBuf::with_capacity(256) };
        Listing { walk: Walk::new(self.clone()), batch: Some(batch) }
    }

    /// Looks at the name of every shard once, after which requests find their
    /// files without listing a directory. Run it when the server starts;
    /// requests work meanwhile.
    ///
    /// # Errors
    ///
    /// Fails if a directory cannot be read.
    pub async fn learn(&self) -> Result<u64, Error> {
        let mut walk = Walk::new(self.clone());
        let mut shards = 0u64;
        while walk.next().await?.is_some() {
            shards = shards.saturating_add(1);
        }
        self.0.shared.totals.set_complete();
        Ok(shards)
    }
}
