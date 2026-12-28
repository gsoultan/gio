use std::time::{Duration, Instant, SystemTime, UNIX_EPOCH};

use gio_format::{Corrupt, FOOTER, Footer, ShardName, Verifier};
use gio_types::Error;
use kinetio::fs::{self, File};

use crate::Store;
use crate::list::Walk;

/// How much is read at a time.
const PIECE: usize = 256 << 10;

/// What a pass found.
#[derive(Clone, Copy, Debug, Default, PartialEq, Eq)]
pub struct Pass {
    /// Shards read.
    pub checked: u64,
    /// Shards set aside.
    pub corrupt: u64,
    /// Shards that could not be read. They stay where they are: a disk that
    /// fails for a moment must not cost a node its shards.
    pub unreadable: u64,
}

/// Reads every shard and compares it with its checksums, to find silent damage
/// while the other shards can still repair it. A damaged one is moved to
/// `corrupt/`, and the healer makes a new one.
pub struct Scrubber {
    store: Store,
    /// Bytes to read per second; zero is without limit.
    rate: u64,
    due: Instant,
    buf: Vec<u8>,
}

impl Store {
    /// A scrubber that reads at most `rate` bytes per second, or as fast as it
    /// can if that is zero.
    #[must_use]
    pub fn scrubber(&self, rate: u64) -> Scrubber {
        Scrubber { store: self.clone(), rate, due: Instant::now(), buf: Vec::new() }
    }
}

impl Scrubber {
    /// Goes over every shard once. `found` is called for each one that is set
    /// aside.
    ///
    /// # Errors
    ///
    /// Fails if a directory cannot be read.
    pub async fn pass(&mut self, mut found: impl FnMut(&ShardName)) -> Result<Pass, Error> {
        let metrics = self.store.metrics().clone();
        self.buf = Vec::with_capacity(PIECE);
        let mut pass = Pass::default();
        let mut walk = Walk::new(self.store.clone());
        while let Some(name) = walk.next().await? {
            match self.check(&name).await {
                Ok(()) => {}
                // Deleted meanwhile.
                Err(Error::NotFound) => continue,
                Err(Error::Corrupt) => {
                    pass.corrupt = pass.corrupt.saturating_add(1);
                    metrics.corrupt.add(1);
                    found(&name);
                }
                Err(_) => {
                    pass.unreadable = pass.unreadable.saturating_add(1);
                    metrics.unreadable.add(1);
                }
            }
            pass.checked = pass.checked.saturating_add(1);
            metrics.scrubbed.add(1);
        }
        self.buf = Vec::new();
        let now = SystemTime::now().duration_since(UNIX_EPOCH).unwrap_or(Duration::ZERO);
        metrics.last_pass.set(now.as_secs().try_into().unwrap_or(i64::MAX));
        Ok(pass)
    }

    async fn check(&mut self, name: &ShardName) -> Result<(), Error> {
        let store = self.store.clone();
        let path = store.0.shard(name);
        let missing = |err: std::io::Error| match err.kind() {
            std::io::ErrorKind::NotFound => Error::NotFound,
            kind => Error::Io(kind),
        };
        let file = File::open(&path).await.map_err(missing)?;
        let meta = file.metadata().await?;
        match self.verify(&file, meta.len(), name).await {
            Err(Error::Corrupt) => {}
            result => return result,
        }
        // Only if the bad file is still the one in place: the healer may have
        // replaced it just now.
        #[cfg(unix)]
        if fs::metadata(&path).await.map_err(missing)?.ino() != meta.ino() {
            return Ok(());
        }
        fs::rename(&path, store.0.corrupt(name)).await.map_err(missing)?;
        Err(Error::Corrupt)
    }

    async fn verify(&mut self, file: &File, size: u64, name: &ShardName) -> Result<(), Error> {
        let at = size.checked_sub(FOOTER as u64).ok_or(Error::Corrupt)?;
        self.read(file, at).await?;
        let footer = Footer::decode(self.buf.first_chunk().ok_or(Corrupt)?)?;
        let right = footer.index == name.index && footer.shards() == name.total;
        if !right || footer.file_size() != Some(size) {
            return Err(Error::Corrupt);
        }
        let mut verifier = Verifier::new(footer);
        let mut at = 0u64;
        while at < size {
            self.read(file, at).await?;
            verifier.push(&self.buf)?;
            at = at.saturating_add(self.buf.len() as u64);
        }
        Ok(verifier.finish()?)
    }

    /// Reads the next piece from `at`, at the rate allowed.
    async fn read(&mut self, file: &File, at: u64) -> Result<(), Error> {
        self.buf.clear();
        let (result, back) = file.read_at(std::mem::take(&mut self.buf), at).await;
        self.buf = back;
        let n = result?;
        self.store.metrics().scrubbed_bytes.add(n as u64);
        if n == 0 {
            return Err(Error::Corrupt);
        }
        let now = Instant::now();
        let nanos = (n as u64).saturating_mul(1_000_000_000).checked_div(self.rate).unwrap_or(0);
        // Time not used is not saved up: that would allow a burst later.
        self.due = self.due.max(now).checked_add(Duration::from_nanos(nanos)).unwrap_or(now);
        // The shortest naps cost more than they give.
        if self.due.duration_since(now) > Duration::from_millis(2) {
            kinetio::time::sleep_until(self.due).await;
        } else {
            // Requests come first.
            kinetio::yield_now().await;
        }
        Ok(())
    }
}
