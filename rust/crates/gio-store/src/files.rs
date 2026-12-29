use std::io::{self, ErrorKind};
use std::path::{Path, PathBuf};
use std::rc::Rc;
use std::sync::Arc;
use std::sync::atomic::AtomicU64;
use std::sync::atomic::Ordering::{Acquire, Relaxed, Release};

use gio_format::temporary_name;
use gio_types::{BlobId, Error};
use kinetio::fs::{self, File};

use crate::ahead::Ahead;
use crate::paths::{Paths, Place};
use crate::{Options, Shard, empty, take};

/// Blobs that each are one file, in the layout of the Go engine:
///
/// ```text
/// <root>/blobs/<digits 1 and 2 of the blob>/<digits 3 and 4>/<blob>
/// <root>/tmp/   uploads under way
/// <root>/lock   held by the process that uses the directory
/// ```
///
/// This is what every core shares of them.
#[derive(Debug)]
pub struct SharedFiles {
    root: PathBuf,
    /// Numbers the files in `tmp`.
    uploads: AtomicU64,
    /// One bit for each of the 65,536 directories: whether it is known to be
    /// there, also after a power loss.
    known: Box<[AtomicU64]>,
    sync: bool,
    _lock: std::fs::File,
}

impl SharedFiles {
    /// Opens the directory `root`, which is created if needed. Removes what
    /// uploads a crash cut off have left. This blocks; call it before the server
    /// starts.
    ///
    /// # Errors
    ///
    /// Fails if the directories cannot be made, or if another process uses them.
    pub fn open(root: &Path, options: Options) -> io::Result<Arc<Self>> {
        let temporary = root.join("tmp");
        for dir in [&root.join("blobs"), &temporary] {
            std::fs::create_dir_all(dir)?;
        }
        let lock = take(root)?;
        empty(&temporary)?;
        if options.sync && cfg!(unix) {
            std::fs::File::open(root)?.sync_all()?;
        }
        Ok(Arc::new(Self {
            root: root.to_owned(),
            uploads: AtomicU64::new(0),
            known: (0..1024).map(|_| AtomicU64::new(0)).collect(),
            sync: options.sync,
            _lock: lock,
        }))
    }
}

/// One core's view of the files. Clones are the same view.
#[derive(Clone, Debug)]
pub struct Files(Rc<Core>);

#[derive(Debug)]
struct Core {
    shared: Arc<SharedFiles>,
    paths: Paths,
}

/// A blob on its way to the disk. Until [`FileUpload::commit`] nobody sees it,
/// and dropped before that it leaves nothing behind.
pub struct FileUpload {
    files: Files,
    blob: BlobId,
    file: File,
    temporary: Place,
    size: u64,
    ahead: Ahead,
    renamed: bool,
}

impl Files {
    /// A view of `shared` for this core.
    #[must_use]
    pub fn new(shared: Arc<SharedFiles>) -> Self {
        Self(Rc::new(Core { shared, paths: Paths::default() }))
    }

    /// Starts to store `blob`.
    ///
    /// # Errors
    ///
    /// Fails if the file cannot be made.
    pub async fn upload(&self, blob: BlobId) -> Result<FileUpload, Error> {
        let Core { shared, paths } = &*self.0;
        let name = temporary_name(blob, shared.uploads.fetch_add(1, Relaxed));
        let temporary = paths.place(&[&shared.root, "tmp".as_ref(), name.as_ref()]);
        let file = File::create(&temporary).await?;
        Ok(FileUpload {
            files: self.clone(),
            blob,
            file,
            temporary,
            size: 0,
            ahead: Ahead::default(),
            renamed: false,
        })
    }

    /// Opens `blob`.
    ///
    /// # Errors
    ///
    /// Fails with [`Error::NotFound`] if there is none.
    pub async fn open(&self, blob: BlobId) -> Result<Shard, Error> {
        let file = File::open(self.0.at(blob, Part::File)).await.map_err(|err| match err.kind() {
            ErrorKind::NotFound => Error::NotFound,
            kind => Error::Io(kind),
        })?;
        let size = file.metadata().await?.len();
        Ok(Shard { file, size })
    }

    /// Deletes `blob`. That there is none is not an error.
    ///
    /// # Errors
    ///
    /// Fails if the disk does.
    pub async fn delete(&self, blob: BlobId) -> Result<(), Error> {
        match fs::remove_file(self.0.at(blob, Part::File)).await {
            Err(err) if err.kind() != ErrorKind::NotFound => Err(err.into()),
            _ => Ok(()),
        }
    }
}

/// What of a blob's path.
enum Part {
    First,
    Second,
    File,
}

impl Core {
    fn at(&self, blob: BlobId, part: Part) -> Place {
        let id = blob.hex();
        let id = id.as_str();
        let first = id.get(..2).unwrap_or_default().as_ref();
        let second = id.get(2..4).unwrap_or_default().as_ref();
        let (root, blobs) = (&*self.shared.root, Path::new("blobs"));
        match part {
            Part::First => self.paths.place(&[root, blobs, first]),
            Part::Second => self.paths.place(&[root, blobs, first, second]),
            Part::File => self.paths.place(&[root, blobs, first, second, id.as_ref()]),
        }
    }

    /// Makes sure that the directory for `blob` is there to stay.
    async fn make_dirs(&self, blob: BlobId) -> io::Result<()> {
        let [first, second, ..] = blob.0;
        let word = self.shared.known.get(usize::from(first) << 2 | usize::from(second >> 6));
        let bit = 1u64 << (second & 63);
        if word.is_some_and(|word| word.load(Acquire) & bit != 0) {
            return Ok(());
        }
        let parent = self.at(blob, Part::First);
        for dir in [&parent, &self.at(blob, Part::Second)] {
            match fs::create_dir(dir).await {
                Err(err) if err.kind() != ErrorKind::AlreadyExists => return Err(err),
                _ => {}
            }
        }
        if self.shared.sync {
            // Even if they were there: another core may have made them just now.
            let blobs = self.paths.place(&[&self.shared.root, "blobs".as_ref()]);
            sync_dir(&blobs).await?;
            sync_dir(&parent).await?;
        }
        if let Some(word) = word {
            word.fetch_or(bit, Release);
        }
        Ok(())
    }
}

async fn sync_dir(dir: &Path) -> io::Result<()> {
    // Windows cannot, and need not, flush a directory.
    if cfg!(windows) { Ok(()) } else { File::open(dir).await?.sync_all().await }
}

impl FileUpload {
    /// Writes the next piece. The buffer comes back as it was.
    ///
    /// # Errors
    ///
    /// Fails if the disk does.
    pub async fn write(&mut self, piece: &mut Vec<u8>) -> Result<(), Error> {
        let (result, back) = self.file.write_all_at(std::mem::take(piece), self.size).await;
        *piece = back;
        result?;
        self.size = self.size.saturating_add(piece.len() as u64);
        if self.files.0.shared.sync {
            self.ahead.grown(&self.file, self.size).await;
        }
        Ok(())
    }

    /// Puts the file in its place. After this it survives a power loss.
    ///
    /// # Errors
    ///
    /// Fails if the disk does.
    pub async fn commit(mut self) -> Result<(), Error> {
        let core = &*self.files.0;
        if core.shared.sync {
            self.file.sync_data().await?;
        }
        core.make_dirs(self.blob).await?;
        fs::rename(&self.temporary, core.at(self.blob, Part::File)).await?;
        self.renamed = true;
        if core.shared.sync {
            sync_dir(&core.at(self.blob, Part::Second)).await?;
        }
        Ok(())
    }
}

impl Drop for FileUpload {
    fn drop(&mut self) {
        if !self.renamed {
            // Blocks for a moment. This happens when a client disconnects, and
            // the task that could wait for it is going away.
            let _ = std::fs::remove_file(&self.temporary);
        }
    }
}
