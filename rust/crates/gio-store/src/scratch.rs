use std::io::ErrorKind;
use std::sync::atomic::Ordering::Relaxed;

use gio_types::{BlobId, Error};
use kinetio::fs::{File, OpenOptions};

use crate::Store;
use crate::paths::Place;

/// A place on the disk for what would take too much memory. Nothing there
/// outlives this, nor the process.
pub struct Scratch {
    store: Store,
    /// Made when it is first needed.
    file: Option<(File, Place)>,
    length: u64,
}

impl Store {
    /// An empty one.
    #[must_use]
    pub fn scratch(&self) -> Scratch {
        Scratch { store: self.clone(), file: None, length: 0 }
    }
}

impl Scratch {
    /// Adds `bytes`, which come back as they were. Returns where they are.
    ///
    /// # Errors
    ///
    /// Fails if the disk does.
    pub async fn append(&mut self, bytes: &mut Vec<u8>) -> Result<u64, Error> {
        if self.file.is_none() {
            let core = &self.store.0;
            let number = core.shared.uploads.fetch_add(1, Relaxed);
            let path = core.temporary(BlobId([0; 16]), number);
            let file =
                OpenOptions::new().read(true).write(true).create(true).truncate(true).open(&path).await?;
            self.file = Some((file, path));
        }
        let (file, _) = self.file.as_ref().ok_or(Error::Io(ErrorKind::Other))?;
        let at = self.length;
        let (result, back) = file.write_all_at(std::mem::take(bytes), at).await;
        *bytes = back;
        result?;
        self.length = at.saturating_add(bytes.len() as u64);
        Ok(at)
    }

    /// Appends to `out` the `length` bytes that are at `at`.
    ///
    /// # Errors
    ///
    /// Fails if the disk does, or if there are fewer.
    pub async fn read(&self, at: u64, length: usize, out: &mut Vec<u8>) -> Result<(), Error> {
        let (file, _) = self.file.as_ref().ok_or(Error::Corrupt)?;
        let start = out.len();
        let end = start.saturating_add(length);
        out.reserve(length);
        while out.len() < end {
            let at = at.saturating_add(out.len().saturating_sub(start) as u64);
            let (result, back) = file.read_at(std::mem::take(out), at).await;
            *out = back;
            match result {
                Ok(0) => return Err(Error::Corrupt),
                Ok(_) => {}
                Err(err) if err.kind() == ErrorKind::Interrupted => {}
                Err(err) => return Err(err.into()),
            }
        }
        out.truncate(end);
        Ok(())
    }
}

impl Drop for Scratch {
    fn drop(&mut self) {
        if let Some((_, path)) = &self.file {
            // Blocks for a moment, which is rare.
            let _ = std::fs::remove_file(path);
        }
    }
}
