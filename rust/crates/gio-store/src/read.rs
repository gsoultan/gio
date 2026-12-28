use std::io::{self, ErrorKind};

use gio_format::ShardName;
use gio_types::{BlobId, Error};
use kinetio::fs::{self, File, ReadDir};

use crate::Store;

/// With more names than this to try, listing the directory is quicker.
const MAX_PROBES: u32 = 64;

/// A shard file open for reading. It stays readable if it is replaced or
/// deleted meanwhile.
#[derive(Debug)]
pub struct Shard {
    file: File,
    size: u64,
}

impl Shard {
    /// The file's length.
    #[must_use]
    pub fn size(&self) -> u64 {
        self.size
    }

    /// The file, to have the kernel send it.
    #[must_use]
    pub fn into_file(self) -> File {
        self.file
    }

    /// Fills the free room of `buf` from offset `at`. The buffer comes back,
    /// also on an error.
    ///
    /// # Errors
    ///
    /// Fails if the disk does, or if the file is shorter than it was.
    pub async fn read(&self, buf: &mut Vec<u8>, at: u64) -> Result<(), Error> {
        loop {
            let (result, back) = self.file.read_at(std::mem::take(buf), at).await;
            *buf = back;
            return match result {
                Ok(0) => Err(Error::Corrupt),
                Ok(_) => Ok(()),
                Err(err) if err.kind() == ErrorKind::Interrupted => continue,
                Err(err) => Err(err.into()),
            };
        }
    }
}

/// Which shards of a blob there are.
#[derive(Clone, Copy, Debug, Default, PartialEq, Eq)]
pub struct Indexes([u64; 4]);

impl Indexes {
    fn insert(&mut self, index: u8) {
        if let Some(word) = self.0.get_mut(usize::from(index / 64)) {
            *word |= 1 << (index % 64);
        }
    }

    /// The indexes, from the lowest.
    pub fn iter(self) -> impl Iterator<Item = u8> {
        (0..=u8::MAX).filter(move |index| {
            self.0.get(usize::from(index / 64)).is_some_and(|word| word >> (index % 64) & 1 == 1)
        })
    }
}

impl Store {
    /// Opens shard `index` of `blob`.
    ///
    /// # Errors
    ///
    /// Fails with [`Error::NotFound`] if this node does not have it.
    pub async fn open(&self, blob: BlobId, index: u8) -> Result<Shard, Error> {
        let core = &self.0;
        for total in core.shared.totals.iter(core.likely.get()) {
            match self.open_file(&ShardName { blob, index, total }).await {
                Err(Error::NotFound) => {}
                result => return result,
            }
        }
        if !core.shared.totals.is_complete() {
            let mut names = self.scan(blob).await?;
            while let Some(name) = names.next().await? {
                if name.index == index {
                    match self.open_file(&name).await {
                        Err(Error::NotFound) => {}
                        result => return result,
                    }
                }
            }
        }
        Err(Error::NotFound)
    }

    async fn open_file(&self, name: &ShardName) -> Result<Shard, Error> {
        let file = File::open(self.0.shard(name)).await.map_err(|err| match err.kind() {
            ErrorKind::NotFound => Error::NotFound,
            kind => Error::Io(kind),
        })?;
        let size = file.metadata().await?.len();
        self.0.likely.set(name.total);
        Ok(Shard { file, size })
    }

    /// Which shards of `blob` this node has.
    ///
    /// # Errors
    ///
    /// Fails if the disk does.
    pub async fn indexes(&self, blob: BlobId) -> Result<Indexes, Error> {
        let mut found = Indexes::default();
        if self.can_probe() {
            for name in self.names(blob) {
                if self.exists(&name).await? {
                    found.insert(name.index);
                }
            }
            return Ok(found);
        }
        let mut names = self.scan(blob).await?;
        while let Some(name) = names.next().await? {
            found.insert(name.index);
        }
        Ok(found)
    }

    /// Deletes shard `index` of `blob`, or all of them without one. That there
    /// is none is not an error.
    ///
    /// # Errors
    ///
    /// Fails if the disk does.
    pub async fn delete(&self, blob: BlobId, index: Option<u8>) -> Result<(), Error> {
        let wanted = |name: &ShardName| index.is_none_or(|index| index == name.index);
        if self.can_probe() || (index.is_some() && self.0.shared.totals.is_complete()) {
            for name in self.names(blob).filter(wanted) {
                self.remove(&name).await?;
            }
            return Ok(());
        }
        let mut names = self.scan(blob).await?;
        while let Some(name) = names.next().await? {
            if wanted(&name) {
                self.remove(&name).await?;
            }
        }
        Ok(())
    }

    /// Removes a file that may not be there.
    pub(crate) async fn remove(&self, name: &ShardName) -> io::Result<()> {
        // Asking first is much cheaper than a failed removal.
        if !self.exists(name).await? {
            return Ok(());
        }
        match fs::remove_file(self.0.shard(name)).await {
            Err(err) if err.kind() != ErrorKind::NotFound => Err(err),
            _ => Ok(()),
        }
    }

    async fn exists(&self, name: &ShardName) -> io::Result<bool> {
        match fs::metadata(self.0.shard(name)).await {
            Ok(_) => Ok(true),
            Err(err) if err.kind() == ErrorKind::NotFound => Ok(false),
            Err(err) => Err(err),
        }
    }

    /// Whether [`Store::names`] has every shard of a blob, and only a few.
    fn can_probe(&self) -> bool {
        let totals = &self.0.shared.totals;
        totals.is_complete() && totals.iter(0).fold(0u32, |sum, n| sum.saturating_add(n.into())) <= MAX_PROBES
    }

    /// Every name a shard of `blob` can have.
    fn names(&self, blob: BlobId) -> impl Iterator<Item = ShardName> {
        self.0.shared.totals.iter(0).flat_map(move |total| {
            (0..=u8::MAX).take(total.into()).map(move |index| ShardName { blob, index, total })
        })
    }

    /// The names of `blob`'s shards, from the directory.
    pub(crate) async fn scan(&self, blob: BlobId) -> io::Result<Names> {
        let [first, ..] = blob.0;
        Ok(Names { dir: fs::read_dir(self.0.dir(first)).await?, blob })
    }
}

/// The files of one blob, as they are found in the directory.
pub(crate) struct Names {
    dir: ReadDir,
    blob: BlobId,
}

impl Names {
    pub(crate) async fn next(&mut self) -> io::Result<Option<ShardName>> {
        while let Some(entry) = self.dir.next_entry().await? {
            let name = ShardName::parse(entry.file_name().as_encoded_bytes());
            if let Some(name) = name.filter(|name| name.blob == self.blob) {
                return Ok(Some(name));
            }
        }
        Ok(None)
    }
}
