use std::cell::RefCell;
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

/// Buffers that paths are put together in, for reuse.
#[derive(Clone, Debug, Default)]
pub(crate) struct Paths(Rc<RefCell<Vec<PathBuf>>>);

/// A path in a buffer that goes back to where it came from.
pub(crate) struct Place {
    paths: Paths,
    path: PathBuf,
}

impl Deref for Place {
    type Target = Path;

    fn deref(&self) -> &Path {
        &self.path
    }
}

impl AsRef<Path> for Place {
    fn as_ref(&self) -> &Path {
        &self.path
    }
}

impl Drop for Place {
    fn drop(&mut self) {
        if let Ok(mut paths) = self.paths.0.try_borrow_mut()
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

impl Paths {
    pub(crate) fn place(&self, parts: &[&Path]) -> Place {
        let kept = self.0.try_borrow_mut().ok().and_then(|mut paths| paths.pop());
        let mut path = kept.unwrap_or_else(|| PathBuf::with_capacity(256));
        join(&mut path, parts);
        Place { paths: self.clone(), path }
    }
}

impl Core {
    fn place(&self, parts: &[&Path]) -> Place {
        self.paths.place(parts)
    }

    /// Where a shard is or would be.
    pub(crate) fn shard(&self, name: &ShardName) -> Place {
        self.place(&[&self.shared.shards, name.path().as_ref()])
    }

    /// Where a damaged shard goes.
    pub(crate) fn corrupt(&self, name: &ShardName) -> Place {
        self.place(&[&self.shared.root, "corrupt".as_ref(), name.file_name().as_ref()])
    }

    /// Where the file of upload `number` is written.
    pub(crate) fn temporary(&self, blob: BlobId, number: u64) -> Place {
        self.place(&[&self.shared.root, "tmp".as_ref(), temporary_name(blob, number).as_ref()])
    }

    /// The directory of a blob's shards.
    pub(crate) fn dir(&self, first: u8) -> Place {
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
