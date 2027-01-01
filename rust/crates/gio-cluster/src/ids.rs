use gio_store::Scratch;
use gio_types::{BlobId, Error};

/// How many bytes of ids are kept in memory before they go to the disk. There
/// are some 260 lists.
const BLOCK: usize = 4 << 10;

/// A list of blobs of any length, of which little is in memory.
#[derive(Default)]
pub(crate) struct Ids {
    recent: Vec<u8>,
    /// Where on the disk the others are.
    blocks: Vec<u64>,
}

impl Ids {
    /// Adds a blob. If this returns true, [`Ids::flush`] is due.
    #[must_use]
    pub(crate) fn push(&mut self, blob: BlobId) -> bool {
        if self.recent.capacity() == 0 {
            // At once: so many lists that grow bit by bit would leave holes
            // between them as large as themselves.
            self.recent.reserve_exact(BLOCK);
        }
        self.recent.extend_from_slice(&blob.0);
        self.recent.len() >= BLOCK
    }

    /// Moves what is in memory to the disk.
    pub(crate) async fn flush(&mut self, scratch: &mut Scratch) -> Result<(), Error> {
        self.recent.resize(BLOCK, 0);
        self.blocks.push(scratch.append(&mut self.recent).await?);
        self.recent.clear();
        Ok(())
    }

    /// Moves some of them to `out`, in place of what was there. Returns false
    /// when none are left. They are in no particular order.
    pub(crate) async fn take(&mut self, scratch: &Scratch, out: &mut Vec<u8>) -> Result<bool, Error> {
        out.clear();
        match self.blocks.pop() {
            Some(at) => scratch.read(at, BLOCK, out).await?,
            None => out.append(&mut self.recent),
        }
        Ok(!out.is_empty())
    }

    /// Moves all of them to `out`, in place of what was there.
    pub(crate) async fn take_all(&mut self, scratch: &Scratch, out: &mut Vec<u8>) -> Result<(), Error> {
        out.clear();
        while let Some(at) = self.blocks.pop() {
            scratch.read(at, BLOCK, out).await?;
        }
        out.append(&mut std::mem::take(&mut self.recent));
        Ok(())
    }
}

/// The blobs in a buffer of ids.
pub(crate) fn blobs(bytes: &[u8]) -> impl Iterator<Item = BlobId> {
    bytes.as_chunks().0.iter().map(|id| BlobId(*id))
}
