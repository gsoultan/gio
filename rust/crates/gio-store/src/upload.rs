use std::io::{self, ErrorKind};
use std::sync::atomic::Ordering::Relaxed;

use gio_format::{ShardName, Tail};
use gio_types::{BlobId, Error};
use kinetio::fs::{self, File};

use crate::Store;
use crate::ahead::Ahead;
use crate::paths::Place;

/// From this length on, a file's space is set aside before it is written.
const ALLOCATE: u64 = 1 << 20;

/// A shard on its way to the disk. Until [`Upload::commit`] nobody sees it, and
/// dropped before that it leaves nothing behind.
pub struct Upload {
    store: Store,
    blob: BlobId,
    index: u8,
    file: File,
    temporary: Place,
    tail: Tail,
    ahead: Ahead,
    renamed: bool,
}

impl Store {
    /// Starts to store shard `index` of `blob`. `length` is how long its file
    /// will be, if that is known.
    ///
    /// # Errors
    ///
    /// Fails if the file cannot be made or the disk has no room for it.
    pub async fn upload(&self, blob: BlobId, index: u8, length: Option<u64>) -> Result<Upload, Error> {
        let number = self.0.shared.uploads.fetch_add(1, Relaxed);
        let temporary = self.0.temporary(blob, number);
        let file = File::create(&temporary).await?;
        let upload = Upload {
            store: self.clone(),
            blob,
            index,
            file,
            temporary,
            tail: Tail::new(),
            ahead: Ahead::default(),
            renamed: false,
        };
        if let Some(length) = length.filter(|length| *length >= ALLOCATE) {
            match upload.file.allocate(0, length).await {
                Err(err) if err.kind() == ErrorKind::StorageFull => return Err(err.into()),
                // Not every file system can. Writing works all the same.
                _ => {}
            }
        }
        Ok(upload)
    }
}

impl Upload {
    /// Writes the next piece of the file. The buffer comes back as it was.
    ///
    /// # Errors
    ///
    /// Fails if the disk does.
    pub async fn write(&mut self, piece: &mut Vec<u8>) -> Result<(), Error> {
        let at = self.tail.file_size();
        self.tail.push(piece);
        let (result, back) = self.file.write_all_at(std::mem::take(piece), at).await;
        *piece = back;
        result?;
        if self.store.0.shared.sync {
            self.ahead.grown(&self.file, self.tail.file_size()).await;
        }
        Ok(())
    }

    /// Checks that the file is complete and puts it in its place, over an
    /// earlier copy if there is one. After this it survives a power loss.
    ///
    /// # Errors
    ///
    /// Fails if the file is not the whole shard it was announced as, or if the
    /// disk fails. An earlier copy is left as it was then, unless flushing the
    /// new name is what failed.
    pub async fn commit(mut self) -> Result<(), Error> {
        let core = &self.store.0;
        let footer = self.tail.footer(self.index)?;
        let name = ShardName { blob: self.blob, index: self.index, total: footer.shards() };
        if core.shared.sync {
            self.file.sync_data().await?;
        }
        // First, so that whoever sees the file can also find it.
        core.shared.totals.add(name.total);
        let path = core.shard(&name);
        fs::rename(&self.temporary, &path).await?;
        self.renamed = true;
        core.likely.set(name.total);
        self.store.remove_others(&name).await?;
        if core.shared.sync {
            core.sync_dir(self.blob).await?;
        }
        Ok(())
    }
}

impl Drop for Upload {
    fn drop(&mut self) {
        if !self.renamed {
            // Blocks for a moment. This happens when a client disconnects, and
            // the task that could wait for it is going away.
            let _ = std::fs::remove_file(&self.temporary);
        }
    }
}

impl Store {
    /// Removes files of the same shard with another total.
    async fn remove_others(&self, name: &ShardName) -> io::Result<()> {
        let core = &self.0;
        if core.shared.totals.is_complete() {
            for total in core.shared.totals.iter(0).filter(|total| *total != name.total) {
                self.remove(&ShardName { total, ..*name }).await?;
            }
            return Ok(());
        }
        let mut names = self.scan(name.blob).await?;
        while let Some(other) = names.next().await? {
            if other.index == name.index && other.total != name.total {
                self.remove(&other).await?;
            }
        }
        Ok(())
    }
}
