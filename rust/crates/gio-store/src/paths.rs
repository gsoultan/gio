use std::io;
use std::ops::Deref;
use std::path::{Path, PathBuf};
use std::rc::Rc;

use gio_format::{ShardName, temporary_name};
use gio_types::BlobId;
use kinetio::fs::File;

use crate::{Core, Shared};

/// Path buffers a core keeps.
const KEEP: usize = 256;

/// A path in a buffer that goes back to its core.
pub(crate) struct Place<'a> {
    core: &'a Core,
    path: PathBuf,
}

impl Deref for Place<'_> {
    type Target = Path;

    fn deref(&self) -> &Path {
        &self.path
    }
}

impl AsRef<Path> for Place<'_> {
    fn as_ref(&self) -> &Path {
        &self.path
    }
}

impl Drop for Place<'_> {
    fn drop(&mut self) {
        if let Ok(mut paths) = self.core.paths.try_borrow_mut()
            && paths.len() < KEEP
        {
            paths.push(std::mem::take(&mut self.path));
        }
    }
}

impl Shared {
    /// Puts the path of a shard in `out`.
    pub(crate) fn locate(&self, name: &ShardName, out: &mut PathBuf) {
        join(out, &[&self.shards, name.path().as_ref()]);
    }
}

/// Puts the parts together in `out`, which keeps its memory.
pub(crate) fn join(out: &mut PathBuf, parts: &[&Path]) {
    out.as_mut_os_string().clear();
    for part in parts {
        out.push(part);
    }
}

impl Core {
    fn place(&self, parts: &[&Path]) -> Place<'_> {
        let kept = self.paths.try_borrow_mut().ok().and_then(|mut paths| paths.pop());
        let mut path = kept.unwrap_or_else(|| PathBuf::with_capacity(256));
        join(&mut path, parts);
        Place { core: self, path }
    }

    /// Where a shard is or would be.
    pub(crate) fn shard(&self, name: &ShardName) -> Place<'_> {
        self.place(&[&self.shared.shards, name.path().as_ref()])
    }

    /// Where a damaged shard goes.
    pub(crate) fn corrupt(&self, name: &ShardName) -> Place<'_> {
        self.place(&[&self.shared.root, "corrupt".as_ref(), name.file_name().as_ref()])
    }

    /// Where the file of upload `number` is written.
    pub(crate) fn temporary(&self, blob: BlobId, number: u64) -> Place<'_> {
        self.place(&[&self.shared.root, "tmp".as_ref(), temporary_name(blob, number).as_ref()])
    }

    /// The directory of a blob's shards.
    pub(crate) fn dir(&self, first: u8) -> Place<'_> {
        let mut digits = [0; 2];
        let name = gio_types::hex::encode(&[first], &mut digits).unwrap_or_default();
        self.place(&[&self.shared.shards, name.as_ref()])
    }

    /// Flushes the names in the directory of `blob`'s shards.
    pub(crate) async fn sync_dir(&self, blob: BlobId) -> io::Result<()> {
        // Windows cannot, and need not, flush a directory.
        if cfg!(windows) {
            return Ok(());
        }
        let [first, ..] = blob.0;
        let at = usize::from(first);
        let open = self.dirs.try_borrow().ok().and_then(|dirs| dirs.get(at)?.clone());
        let dir = match open {
            Some(dir) => dir,
            None => {
                let dir = Rc::new(File::open(self.dir(first)).await?);
                if let Ok(mut dirs) = self.dirs.try_borrow_mut()
                    && let Some(slot) = dirs.get_mut(at)
                {
                    *slot = Some(dir.clone());
                }
                dir
            }
        };
        dir.sync_all().await
    }
}
